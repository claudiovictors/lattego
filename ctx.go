package latte

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
)

// maxInlineParams is how many route params fit in Ctx without heap allocation.
const maxInlineParams = 16

// Pre-allocated header values shared across requests. Assigning them directly
// into the header map avoids one allocation per response. They must never be
// mutated in place (http.Header.Add is safe: it appends into a new slice).
var (
	ctJSON  = []string{"application/json; charset=utf-8"}
	ctText  = []string{"text/plain; charset=utf-8"}
	ctHTML  = []string{"text/html; charset=utf-8"}
	ctOctet = []string{"application/octet-stream"}
)

// setDefaultContentType sets Content-Type only if the handler did not set one.
func setDefaultContentType(h http.Header, v []string) {
	if _, ok := h["Content-Type"]; !ok {
		h["Content-Type"] = v
	}
}

// UploadedFile wraps a multipart.FileHeader with convenient helpers.
type UploadedFile struct {
	Header   *multipart.FileHeader
	Filename string
	Size     int64
}

// Open opens and returns the uploaded file stream. The caller must close it.
func (u *UploadedFile) Open() (multipart.File, error) {
	if u == nil || u.Header == nil {
		return nil, errors.New("latte: empty uploaded file")
	}
	return u.Header.Open()
}

// Ext returns the lowercase file extension, including the leading dot.
func (u *UploadedFile) Ext() string {
	if u == nil {
		return ""
	}
	return strings.ToLower(filepath.Ext(u.Filename))
}

// MIME returns the Content-Type reported by the client for this file.
// It is client-controlled, so do not trust it for security decisions.
func (u *UploadedFile) MIME() string {
	if u == nil || u.Header == nil {
		return ""
	}
	return u.Header.Header.Get("Content-Type")
}

// Ctx is the request/response context passed to handlers and middleware.
//
// Contexts are pooled and reused: a Ctx is only valid until its handler
// returns. Do not keep it or use it from another goroutine after that; copy
// the values you need instead.
type Ctx struct {
	app           *App
	w             http.ResponseWriter
	r             *http.Request
	path          string
	routePath     string
	status        int
	writtenStatus int
	wroteHeader   bool

	// Fixed-size param storage avoids heap allocation for typical routes.
	paramKeys  [maxInlineParams]string
	paramVals  [maxInlineParams]string
	paramCount int
	extraKeys  []string
	extraVals  []string

	handlers []HandlerFunc
	index    int
	aborted  bool

	queryCache  url.Values
	body        []byte
	bodyErr     error
	bodyRead    bool
	bodyLimited bool
	formParsed  bool
	locals      map[string]any
	session     *Session
}

func (c *Ctx) reset(w http.ResponseWriter, r *http.Request, path string) {
	c.w = w
	c.r = r
	c.path = path
	c.routePath = ""
	c.status = 0
	c.writtenStatus = 0
	c.wroteHeader = false
	c.paramCount = 0
	c.extraKeys = c.extraKeys[:0]
	c.extraVals = c.extraVals[:0]
	c.handlers = nil
	c.index = -1
	c.aborted = false
	c.queryCache = nil
	c.body = nil
	c.bodyErr = nil
	c.bodyRead = false
	c.bodyLimited = false
	c.formParsed = false
	c.session = nil
}

// clear drops references so pooled contexts do not keep request data alive.
func (c *Ctx) clear() {
	c.w = nil
	c.r = nil
	c.handlers = nil
	c.queryCache = nil
	c.body = nil
	c.bodyErr = nil
	if len(c.locals) > 0 {
		clear(c.locals)
	}
	c.session = nil
}

// Session returns the request session.
// Values persist only when the Session middleware is registered.
func (c *Ctx) Session() *Session {
	if c.session == nil {
		c.session = newSession()
	}
	return c.session
}

func (c *Ctx) setParam(key, val string) {
	if c.paramCount < maxInlineParams {
		c.paramKeys[c.paramCount] = key
		c.paramVals[c.paramCount] = val
		c.paramCount++
		return
	}
	c.extraKeys = append(c.extraKeys, key)
	c.extraVals = append(c.extraVals, val)
	c.paramCount++
}

// rollbackParams restores the param count after a failed router branch,
// trimming any overflow params added by that branch.
func (c *Ctx) rollbackParams(count int) {
	c.paramCount = count
	extra := count - maxInlineParams
	if extra < 0 {
		extra = 0
	}
	if len(c.extraKeys) > extra {
		c.extraKeys = c.extraKeys[:extra]
		c.extraVals = c.extraVals[:extra]
	}
}

// --- Middleware chain flow ---

// Next runs the remaining middleware and the route handler.
//
// A middleware that returns without calling Next does not stop the chain,
// unless it already wrote a response or returned a non-nil error. Call Abort
// to stop the chain without writing. A non-nil error also stops the chain and,
// when nothing has been written, is handled by the app error handler.
func (c *Ctx) Next() error {
	c.index++
	for c.index < len(c.handlers) {
		if c.aborted {
			return nil
		}
		h := c.handlers[c.index]
		if h == nil {
			c.index++
			continue
		}
		start := c.index
		err := h(c)
		// Next was called: the rest of the chain already ran inside h.
		if c.index != start {
			return err
		}
		if err != nil || c.aborted || c.wroteHeader {
			return err
		}
		c.index++
	}
	return nil
}

// Abort prevents any remaining middleware or handlers in the chain from running.
func (c *Ctx) Abort() {
	c.aborted = true
}

// IsAborted reports whether Abort was called on this context.
func (c *Ctx) IsAborted() bool {
	return c.aborted
}

// AbortWithStatus aborts the chain and sends the given HTTP status code.
func (c *Ctx) AbortWithStatus(code int) {
	c.aborted = true
	_ = c.SendStatus(code)
}

// AbortWithJSON aborts the chain and sends a JSON response with the given status code.
func (c *Ctx) AbortWithJSON(code int, data any) {
	c.aborted = true
	_ = c.JSON(code, data)
}

// --- Per-request locals ---

// Set stores a value in the per-request locals map (shared between middleware and handlers).
func (c *Ctx) Set(key string, val any) {
	if c.locals == nil {
		c.locals = make(map[string]any, 4)
	}
	c.locals[key] = val
}

// Get retrieves a value stored with Set, or nil.
func (c *Ctx) Get(key string) any {
	if c.locals == nil {
		return nil
	}
	return c.locals[key]
}

// GetString retrieves a string value stored with Set, or "".
func (c *Ctx) GetString(key string) string {
	v, _ := c.Get(key).(string)
	return v
}

// --- Route parameters ---

// Param returns a URL parameter value, or the optional default if it is empty or missing.
func (c *Ctx) Param(name string, defaultVal ...string) string {
	if v, ok := c.ParamOk(name); ok && v != "" {
		return v
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return ""
}

// ParamOk returns a URL parameter value and whether it exists in the matched route.
func (c *Ctx) ParamOk(name string) (string, bool) {
	inline := c.paramCount
	if inline > maxInlineParams {
		inline = maxInlineParams
	}
	for i := inline - 1; i >= 0; i-- {
		if c.paramKeys[i] == name {
			return c.paramVals[i], true
		}
	}
	for i := len(c.extraKeys) - 1; i >= 0; i-- {
		if c.extraKeys[i] == name {
			return c.extraVals[i], true
		}
	}
	return "", false
}

// ParamInt parses a URL parameter as an int, returning the optional default (or 0) on failure.
func (c *Ctx) ParamInt(name string, defaultVal ...int) int {
	v, err := c.ParamIntOk(name)
	if err != nil {
		if len(defaultVal) > 0 {
			return defaultVal[0]
		}
		return 0
	}
	return v
}

// ParamIntOk parses a URL parameter as an int and returns any conversion error.
func (c *Ctx) ParamIntOk(name string) (int, error) {
	raw, ok := c.ParamOk(name)
	if !ok || raw == "" {
		return 0, fmt.Errorf("latte: missing param %q", name)
	}
	return strconv.Atoi(raw)
}

// ParamInt64 parses a URL parameter as an int64, returning the optional default (or 0) on failure.
func (c *Ctx) ParamInt64(name string, defaultVal ...int64) int64 {
	if raw, ok := c.ParamOk(name); ok && raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return v
		}
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return 0
}

// ParamFloat parses a URL parameter as a float64, returning the optional default (or 0) on failure.
func (c *Ctx) ParamFloat(name string, defaultVal ...float64) float64 {
	v, err := c.ParamFloatOk(name)
	if err != nil {
		if len(defaultVal) > 0 {
			return defaultVal[0]
		}
		return 0
	}
	return v
}

// ParamFloatOk parses a URL parameter as a float64 and returns any conversion error.
func (c *Ctx) ParamFloatOk(name string) (float64, error) {
	raw, ok := c.ParamOk(name)
	if !ok || raw == "" {
		return 0, fmt.Errorf("latte: missing param %q", name)
	}
	return strconv.ParseFloat(raw, 64)
}

// ParamBool parses a URL parameter as a bool, returning the optional default (or false) on failure.
func (c *Ctx) ParamBool(name string, defaultVal ...bool) bool {
	if raw, ok := c.ParamOk(name); ok && raw != "" {
		if v, err := strconv.ParseBool(raw); err == nil {
			return v
		}
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return false
}

// Params returns a new map with all matched route parameters.
func (c *Ctx) Params() map[string]string {
	out := make(map[string]string, c.paramCount)
	inline := c.paramCount
	if inline > maxInlineParams {
		inline = maxInlineParams
	}
	for i := 0; i < inline; i++ {
		out[c.paramKeys[i]] = c.paramVals[i]
	}
	for i := range c.extraKeys {
		out[c.extraKeys[i]] = c.extraVals[i]
	}
	return out
}

// --- Query parameters ---

// ensureQuery parses the query string once per request and caches it.
func (c *Ctx) ensureQuery() url.Values {
	if c.queryCache == nil && c.r != nil {
		c.queryCache = c.r.URL.Query()
	}
	return c.queryCache
}

// Query returns a query string parameter, or the optional default if it is empty or missing.
func (c *Ctx) Query(name string, defaultVal ...string) string {
	if v := c.ensureQuery().Get(name); v != "" {
		return v
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return ""
}

// QueryOk returns a query string parameter and whether the key is present.
func (c *Ctx) QueryOk(name string) (string, bool) {
	q := c.ensureQuery()
	if !q.Has(name) {
		return "", false
	}
	return q.Get(name), true
}

// QueryInt parses a query parameter as an int, returning the optional default (or 0) on failure.
func (c *Ctx) QueryInt(name string, defaultVal ...int) int {
	if raw, ok := c.QueryOk(name); ok && raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			return v
		}
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return 0
}

// QueryFloat parses a query parameter as a float64, returning the optional default (or 0) on failure.
func (c *Ctx) QueryFloat(name string, defaultVal ...float64) float64 {
	if raw, ok := c.QueryOk(name); ok && raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil {
			return v
		}
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return 0
}

// QueryBool parses a query parameter as a bool, returning the optional default (or false) on failure.
func (c *Ctx) QueryBool(name string, defaultVal ...bool) bool {
	if raw, ok := c.QueryOk(name); ok && raw != "" {
		if v, err := strconv.ParseBool(raw); err == nil {
			return v
		}
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return false
}

// Queries returns a flat map with the first value of each query key.
func (c *Ctx) Queries() map[string]string {
	q := c.ensureQuery()
	out := make(map[string]string, len(q))
	for k, vals := range q {
		if len(vals) > 0 {
			out[k] = vals[0]
		}
	}
	return out
}

// --- Request body limits ---

// limitBody wraps the request body with http.MaxBytesReader once per request.
// Unlike io.LimitReader, it reports an error instead of silently truncating,
// so oversized JSON fails clearly and the server can close the connection.
func (c *Ctx) limitBody() {
	if c.bodyLimited || c.r == nil || c.r.Body == nil {
		return
	}
	c.bodyLimited = true
	c.r.Body = http.MaxBytesReader(c.w, c.r.Body, c.app.config.MaxBodyBytes)
}

// --- Forms & file uploads ---

func (c *Ctx) ensureFormParsed() {
	if c.formParsed || c.r == nil {
		return
	}
	c.formParsed = true
	c.limitBody()
	if strings.HasPrefix(c.r.Header.Get("Content-Type"), "multipart/form-data") {
		_ = c.r.ParseMultipartForm(c.app.config.MaxBodyBytes)
	} else {
		_ = c.r.ParseForm()
	}
}

// Form returns a form field value (multipart or urlencoded), or the optional default.
func (c *Ctx) Form(name string, defaultVal ...string) string {
	c.ensureFormParsed()
	if c.r != nil {
		if v := c.r.FormValue(name); v != "" {
			return v
		}
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return ""
}

// FormInt parses a form field as an int, returning the optional default (or 0) on failure.
func (c *Ctx) FormInt(name string, defaultVal ...int) int {
	if raw := c.Form(name); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			return v
		}
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return 0
}

// FormFloat parses a form field as a float64, returning the optional default (or 0) on failure.
func (c *Ctx) FormFloat(name string, defaultVal ...float64) float64 {
	if raw := c.Form(name); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil {
			return v
		}
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return 0
}

// FormBool parses a form field as a bool, returning the optional default (or false) on failure.
func (c *Ctx) FormBool(name string, defaultVal ...bool) bool {
	if raw := c.Form(name); raw != "" {
		if v, err := strconv.ParseBool(raw); err == nil {
			return v
		}
	}
	if len(defaultVal) > 0 {
		return defaultVal[0]
	}
	return false
}

// FormFile returns the uploaded file for the given form field, or nil if absent.
func (c *Ctx) FormFile(name string) *UploadedFile {
	f, err := c.FormFileE(name)
	if err != nil {
		return nil
	}
	return f
}

// FormFileE returns the uploaded file for the given form field along with any error.
func (c *Ctx) FormFileE(name string) (*UploadedFile, error) {
	if c.r == nil {
		return nil, errors.New("latte: nil request")
	}
	c.ensureFormParsed()
	f, hdr, err := c.r.FormFile(name)
	if err != nil {
		return nil, err
	}
	_ = f.Close() // only the header is needed; Open() reopens it on demand
	return &UploadedFile{Header: hdr, Filename: hdr.Filename, Size: hdr.Size}, nil
}

// FormFiles returns all uploaded files for a multi-file form field.
func (c *Ctx) FormFiles(name string) ([]*UploadedFile, error) {
	if c.r == nil {
		return nil, errors.New("latte: nil request")
	}
	c.ensureFormParsed()
	if c.r.MultipartForm == nil || c.r.MultipartForm.File == nil {
		return nil, http.ErrMissingFile
	}
	headers := c.r.MultipartForm.File[name]
	if len(headers) == 0 {
		return nil, http.ErrMissingFile
	}
	out := make([]*UploadedFile, 0, len(headers))
	for _, hdr := range headers {
		out = append(out, &UploadedFile{Header: hdr, Filename: hdr.Filename, Size: hdr.Size})
	}
	return out, nil
}

// Move saves an uploaded file into dstDir (created if needed) and returns the destination path.
// It accepts *UploadedFile or *multipart.FileHeader and optionally overrides the filename.
// Only the base name is used, so a client cannot write outside dstDir.
func (c *Ctx) Move(dstDir string, file any, customName ...string) (string, error) {
	uf, err := unwrapUploadedFile(file)
	if err != nil {
		return "", err
	}
	if dstDir == "" {
		dstDir = "."
	}

	name := filepath.Base(uf.Filename)
	if len(customName) > 0 && customName[0] != "" {
		name = filepath.Base(customName[0])
	}
	if name == "" || name == "." || name == ".." || name == string(filepath.Separator) {
		return "", errors.New("latte: invalid upload filename")
	}

	dstPath := filepath.Join(dstDir, name)
	if err := c.SaveFile(uf, dstPath); err != nil {
		return "", err
	}
	return dstPath, nil
}

// SaveFile writes an uploaded file (*UploadedFile or *multipart.FileHeader) to the exact dstPath.
func (c *Ctx) SaveFile(file any, dstPath string) error {
	uf, err := unwrapUploadedFile(file)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}

	src, err := uf.Open()
	if err != nil {
		return err
	}
	defer src.Close()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return err
	}
	return dst.Close() // report flush errors instead of ignoring them
}

func unwrapUploadedFile(file any) (*UploadedFile, error) {
	switch v := file.(type) {
	case nil:
		return nil, errors.New("latte: file is nil")
	case *UploadedFile:
		if v == nil || v.Header == nil {
			return nil, errors.New("latte: file is nil")
		}
		return v, nil
	case *multipart.FileHeader:
		if v == nil {
			return nil, errors.New("latte: file header is nil")
		}
		return &UploadedFile{Header: v, Filename: v.Filename, Size: v.Size}, nil
	default:
		return nil, fmt.Errorf("latte: unsupported file type %T", file)
	}
}

// --- Request body & binding ---

// Body reads and caches the raw request body (bounded by Config.MaxBodyBytes).
// Use BodyE to also get the read error, e.g. when the body is too large.
func (c *Ctx) Body() []byte {
	b, _ := c.BodyE()
	return b
}

// BodyE reads and caches the raw request body and returns any read error.
// An oversized body returns an *http.MaxBytesError.
func (c *Ctx) BodyE() ([]byte, error) {
	if c.bodyRead {
		return c.body, c.bodyErr
	}
	c.bodyRead = true
	if c.r == nil || c.r.Body == nil {
		return nil, nil
	}
	c.limitBody()
	c.body, c.bodyErr = io.ReadAll(c.r.Body)
	return c.body, c.bodyErr
}

// BodyString returns the request body as a string.
func (c *Ctx) BodyString() string {
	return string(c.Body())
}

// BindJSON decodes the JSON request body into dst.
func (c *Ctx) BindJSON(dst any) error {
	raw, err := c.BodyE()
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return errors.New("latte: empty request body")
	}
	return json.Unmarshal(raw, dst)
}

// Bind parses the request payload into dst, choosing JSON or form decoding from Content-Type.
func (c *Ctx) Bind(dst any) error {
	if c.r == nil {
		return errors.New("latte: nil request")
	}
	ct := strings.ToLower(c.Header("Content-Type"))
	switch {
	case strings.Contains(ct, "application/x-www-form-urlencoded"),
		strings.Contains(ct, "multipart/form-data"):
		return c.BindForm(dst)
	case strings.Contains(ct, "application/json"):
		return c.BindJSON(dst)
	default:
		raw, err := c.BodyE()
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return errors.New("latte: empty request body")
		}
		return json.Unmarshal(raw, dst)
	}
}

// BindForm fills a struct pointer from form values using `form` or `json` struct tags.
// Untagged fields use the lowercase field name. Supports string, int, uint, float and bool fields.
func (c *Ctx) BindForm(dst any) error {
	c.ensureFormParsed()
	rv := reflect.ValueOf(dst)
	if rv.Kind() != reflect.Pointer || rv.IsNil() || rv.Elem().Kind() != reflect.Struct {
		return errors.New("latte: BindForm destination must be a non-nil pointer to struct")
	}
	sv := rv.Elem()
	st := sv.Type()

	for i := 0; i < st.NumField(); i++ {
		field := st.Field(i)
		if !field.IsExported() {
			continue
		}
		fv := sv.Field(i)
		if !fv.CanSet() {
			continue
		}

		key := field.Tag.Get("form")
		if key == "" {
			key = field.Tag.Get("json")
			if idx := strings.IndexByte(key, ','); idx != -1 {
				key = key[:idx]
			}
		}
		if key == "-" {
			continue
		}
		if key == "" {
			key = strings.ToLower(field.Name)
		}

		if !c.r.Form.Has(key) {
			continue
		}
		if err := assignReflectValue(fv, c.r.FormValue(key)); err != nil {
			return fmt.Errorf("latte: field %s: %w", field.Name, err)
		}
	}
	return nil
}

func assignReflectValue(fv reflect.Value, raw string) error {
	switch fv.Kind() {
	case reflect.String:
		fv.SetString(raw)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(raw, 10, fv.Type().Bits())
		if err != nil {
			return err
		}
		fv.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := strconv.ParseUint(raw, 10, fv.Type().Bits())
		if err != nil {
			return err
		}
		fv.SetUint(n)
	case reflect.Float32, reflect.Float64:
		f, err := strconv.ParseFloat(raw, fv.Type().Bits())
		if err != nil {
			return err
		}
		fv.SetFloat(f)
	case reflect.Bool:
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return err
		}
		fv.SetBool(b)
	}
	return nil
}

// --- Headers & cookies ---

// Status sets the HTTP status code for the response and returns Ctx for chaining.
func (c *Ctx) Status(code int) *Ctx {
	c.status = code
	return c
}

// StatusCode returns the HTTP status code written (or pending) for this response.
func (c *Ctx) StatusCode() int {
	if c.writtenStatus != 0 {
		return c.writtenStatus
	}
	if c.status != 0 {
		return c.status
	}
	return http.StatusOK
}

// SetHeader sets a response HTTP header and returns Ctx for chaining.
func (c *Ctx) SetHeader(key, value string) *Ctx {
	c.w.Header().Set(key, value)
	return c
}

// Header returns the value of a request HTTP header.
func (c *Ctx) Header(key string) string {
	if c.r == nil {
		return ""
	}
	return c.r.Header.Get(key)
}

// ContentType sets the Content-Type response header and returns Ctx for chaining.
func (c *Ctx) ContentType(ct string) *Ctx {
	c.w.Header().Set("Content-Type", ct)
	return c
}

// SetCookie adds a Set-Cookie header to the response.
func (c *Ctx) SetCookie(cookie *http.Cookie) *Ctx {
	if cookie != nil {
		http.SetCookie(c.w, cookie)
	}
	return c
}

// Cookie returns the value of a request cookie, or "" if not present.
func (c *Ctx) Cookie(name string) string {
	if c.r == nil {
		return ""
	}
	ck, err := c.r.Cookie(name)
	if err != nil {
		return ""
	}
	return ck.Value
}

// writeHeader sends the status line once, using c.status or defaultCode.
func (c *Ctx) writeHeader(defaultCode int) {
	if c.wroteHeader {
		return
	}
	code := c.status
	if code == 0 {
		code = defaultCode
	}
	c.writtenStatus = code
	c.wroteHeader = true
	c.w.WriteHeader(code)
}

// --- Response writers ---

// JSON serializes data as JSON. All of these forms work:
//
//	ctx.JSON(data)
//	ctx.JSON(http.StatusCreated, data)
//	ctx.Status(404).JSON(data)
func (c *Ctx) JSON(args ...any) error {
	var data any
	switch len(args) {
	case 0:
		data = Map{}
	case 1:
		data = args[0]
	default:
		if code, ok := args[0].(int); ok {
			c.status = code
			data = args[1]
		} else {
			data = args[0]
		}
	}

	buf := c.app.getBuffer()
	defer c.app.putBuffer(buf)

	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(data); err != nil {
		return err
	}

	out := buf.Bytes()
	if n := len(out); n > 0 && out[n-1] == '\n' {
		out = out[:n-1] // Encoder always appends a newline
	}

	setDefaultContentType(c.w.Header(), ctJSON)
	c.writeHeader(http.StatusOK)
	_, err := c.w.Write(out)
	return err
}

// Map sends a Map as JSON, optionally taking a status code.
//
//	ctx.Status(404).Map(latte.Map{"message": "user not found"})
func (c *Ctx) Map(data Map, status ...int) error {
	if len(status) > 0 {
		c.status = status[0]
	}
	return c.JSON(data)
}

// Send writes a flexible response: string, []byte, int, fmt.Stringer, or JSON for anything else.
// Supports both ctx.Send(data) and ctx.Send(statusCode, data).
func (c *Ctx) Send(args ...any) error {
	if len(args) == 0 {
		return c.SendStatus(c.StatusCode())
	}
	payload := args[0]
	if len(args) >= 2 {
		if code, ok := args[0].(int); ok {
			c.status = code
			payload = args[1]
		}
	}

	switch v := payload.(type) {
	case string:
		return c.Text(v)
	case []byte:
		setDefaultContentType(c.w.Header(), ctOctet)
		c.writeHeader(http.StatusOK)
		_, err := c.w.Write(v)
		return err
	case int:
		return c.Text(strconv.Itoa(v))
	case fmt.Stringer:
		return c.Text(v.String())
	default:
		return c.JSON(v)
	}
}

// Text writes a plain-text response.
func (c *Ctx) Text(s string) error {
	setDefaultContentType(c.w.Header(), ctText)
	c.writeHeader(http.StatusOK)
	_, err := io.WriteString(c.w, s)
	return err
}

// String writes a formatted plain-text response (fmt.Sprintf style).
func (c *Ctx) String(format string, args ...any) error {
	if len(args) == 0 {
		return c.Text(format)
	}
	return c.Text(fmt.Sprintf(format, args...))
}

// HTML writes a raw HTML response. The string is not escaped.
func (c *Ctx) HTML(html string) error {
	setDefaultContentType(c.w.Header(), ctHTML)
	c.writeHeader(http.StatusOK)
	_, err := io.WriteString(c.w, html)
	return err
}

// Render executes the named HTML template with optional data and writes the result.
// The template is rendered into a buffer first, so a render error never sends a half page.
func (c *Ctx) Render(name string, data ...any) error {
	if c.app.templates == nil {
		return errors.New("latte: template engine not configured (set Config.View)")
	}

	var model any
	if len(data) > 0 {
		model = data[0]
	}

	buf := c.app.getBuffer()
	defer c.app.putBuffer(buf)

	if err := c.app.templates.render(buf, name, model); err != nil {
		return err
	}

	setDefaultContentType(c.w.Header(), ctHTML)
	c.writeHeader(http.StatusOK)
	_, err := c.w.Write(buf.Bytes())
	return err
}

// SendStatus writes an empty response body with the given HTTP status code.
func (c *Ctx) SendStatus(code int) error {
	c.status = code
	c.writeHeader(code)
	return nil
}

// Redirect redirects the client to targetURL with an optional status code (defaults to 302 Found).
func (c *Ctx) Redirect(targetURL string, status ...int) error {
	code := http.StatusFound
	if len(status) > 0 && status[0] >= 300 && status[0] < 400 {
		code = status[0]
	} else if c.status >= 300 && c.status < 400 {
		code = c.status
	}
	c.writtenStatus = code
	c.wroteHeader = true
	http.Redirect(c.w, c.r, targetURL, code)
	return nil
}

// SendFile serves a file from disk (with Range, If-Modified-Since and content-type detection).
// Never pass a path built from raw user input without validating it first.
func (c *Ctx) SendFile(filePath string) error {
	c.writtenStatus = http.StatusOK
	c.wroteHeader = true
	http.ServeFile(c.w, c.r, filepath.Clean(filePath))
	return nil
}

// Download serves a file from disk with Content-Disposition: attachment.
// Non-ASCII file names are encoded per RFC 2231 so browsers show them correctly.
func (c *Ctx) Download(filePath string, filename ...string) error {
	name := filepath.Base(filePath)
	if len(filename) > 0 && filename[0] != "" {
		name = filepath.Base(filename[0])
	}
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": name})
	if disposition == "" {
		disposition = "attachment"
	}
	c.w.Header().Set("Content-Disposition", disposition)
	return c.SendFile(filePath)
}

// --- Request metadata & config access ---

// Method returns the HTTP request method.
func (c *Ctx) Method() string {
	if c.r == nil {
		return ""
	}
	return c.r.Method
}

// Path returns the normalized request URL path.
func (c *Ctx) Path() string {
	return c.path
}

// FullPath returns the matched route pattern (e.g. "/users/:id"), or "" for unmatched requests.
func (c *Ctx) FullPath() string {
	return c.routePath
}

// Host returns the request Host header.
func (c *Ctx) Host() string {
	if c.r == nil {
		return ""
	}
	return c.r.Host
}

// UserAgent returns the User-Agent request header.
func (c *Ctx) UserAgent() string {
	return c.Header("User-Agent")
}

// IsAJAX reports whether the request has X-Requested-With: XMLHttpRequest.
func (c *Ctx) IsAJAX() bool {
	return strings.EqualFold(c.Header("X-Requested-With"), "XMLHttpRequest")
}

// IP returns the client IP address.
//
// By default it uses the TCP peer address. With Config.TrustProxyHeaders it
// first checks X-Forwarded-For (left-most entry) and X-Real-IP.
func (c *Ctx) IP() string {
	if c.r == nil {
		return ""
	}
	if c.app.config.TrustProxyHeaders {
		if xff := c.r.Header.Get("X-Forwarded-For"); xff != "" {
			if idx := strings.IndexByte(xff, ','); idx != -1 {
				xff = xff[:idx]
			}
			if ip := strings.TrimSpace(xff); ip != "" {
				return ip
			}
		}
		if xrip := strings.TrimSpace(c.r.Header.Get("X-Real-IP")); xrip != "" {
			return xrip
		}
	}
	if host, _, err := net.SplitHostPort(c.r.RemoteAddr); err == nil {
		return host
	}
	return c.r.RemoteAddr
}

// Context returns the request's context.Context (cancelled when the client disconnects).
func (c *Ctx) Context() context.Context {
	if c.r == nil {
		return context.Background()
	}
	return c.r.Context()
}

// Request returns the underlying *http.Request.
func (c *Ctx) Request() *http.Request {
	return c.r
}

// Response returns the underlying http.ResponseWriter.
func (c *Ctx) Response() http.ResponseWriter {
	return c.w
}

// App returns the parent *App instance.
func (c *Ctx) App() *App {
	return c.app
}

// Env reads a configuration/environment key (see App.Env).
func (c *Ctx) Env(key string, defaultVal ...string) string {
	return c.app.Env(key, defaultVal...)
}
