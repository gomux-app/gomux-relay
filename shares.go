package main

// Install links (/v1/shares): a desktop lends a built iOS app to a phone that is not on its
// network. The relay never stores the app: when the phone's installer asks for a byte range,
// the relay queues the request, the desktop picks it up with a long poll (/wait) and posts that
// range back (/data/<id>), and the relay streams it straight into the phone's response.
//
// Desktop side (X-GoMux-Device + X-GoMux-Key, the relay key the desktop registered on its
// control connection; see identity.go):
//
//	POST   /v1/shares                  {bundleId, version, build, title, size, iconSize}
//	                                   → 201 {token, url, expiresAt}
//	GET    /v1/shares/<token>/wait      → 200 {id, kind: "ipa"|"icon", start, end} | 204 nothing yet
//	                                     | 410 link gone
//	POST   /v1/shares/<token>/data/<id> body = bytes start…end of that file
//	DELETE /v1/shares/<token>
//
// Errors are {"error": code, "message": text}: unauthorized (401), too_large (413), disabled
// (404, install links off), not_found (404), too_many (429).
//
// Phone side (the token is the secret, https only — iOS installs only from https):
//
//	GET /i/<token>                   HTML page with the install button; with Accept:
//	                                 application/json the link's status (title, version, build,
//	                                 size, expiresAt, online, icon, transfer)
//	GET /i/<token>/info              the same status, always JSON (what the phone app's card reads)
//	GET /i/<token>/manifest.plist    what itms-services reads
//	GET /i/<token>/app.ipa           the app (Range supported; HEAD answers from the metadata)
//	GET /i/<token>/icon.png          the icon, when the desktop sent one

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	shareTTL            = 30 * time.Minute
	shareMaxSize        = 2 << 30 // 2 GiB
	shareMaxIcon        = 1 << 20
	shareMaxPerDesktop  = 8
	shareWaitHold       = 50 * time.Second // the desktop's own timeout is 60 s
	shareFetchTimeout   = 60 * time.Second // how long a phone waits for the desktop to answer
	shareOnlineGrace    = 15 * time.Second // between two waits the desktop still counts as online
	shareQueueSize      = 64
	shareJanitorEvery   = 30 * time.Second
	shareMaxMetaRequest = 64 << 10
)

type shareMeta struct {
	BundleID string `json:"bundleId"`
	Version  string `json:"version"`
	Build    string `json:"build"`
	Title    string `json:"title"`
	Size     int64  `json:"size"`
	IconSize int64  `json:"iconSize"`
}

type shareTransfer struct {
	StartedAt time.Time
	UpdatedAt time.Time
	Sent      int64
	Done      bool
}

type share struct {
	token    string
	deviceID string
	meta     shareMeta
	expires  time.Time
	queue    chan *shareFetch
	gone     chan struct{}

	// guarded by shareStore.mu
	pending  map[string]*shareFetch
	waiting  int
	lastSeen time.Time
	transfer *shareTransfer
	closed   bool
}

// shareFetch is one range a phone asked for, waiting for (then fed by) the desktop.
type shareFetch struct {
	id         string
	kind       string // "ipa" | "icon"
	start, end int64  // inclusive
	accepted   chan struct{}
	cancelled  chan struct{}
	pr         *io.PipeReader
	pw         *io.PipeWriter
}

type shareStore struct {
	mu     sync.Mutex
	base   string // public https origin, e.g. https://relay.example.com; "" = install links off
	shares map[string]*share
	keys   *desktopKeys
	now    func() time.Time
}

func newShareStore(keys *desktopKeys) *shareStore {
	return &shareStore{shares: map[string]*share{}, keys: keys, now: time.Now}
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func writeShareError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": code, "message": message})
}

// desktop checks the two headers against the registered relay key; it never registers one.
func (s *shareStore) desktop(w http.ResponseWriter, req *http.Request) (string, bool) {
	if s.base == "" {
		writeShareError(w, http.StatusNotFound, "disabled", "install links are off on this relay")
		return "", false
	}
	id := req.Header.Get("X-GoMux-Device")
	key := req.Header.Get("X-GoMux-Key")
	if id == "" || key == "" || !s.keys.verify(id, key) {
		writeShareError(w, http.StatusUnauthorized, "unauthorized", "this desktop has not registered its relay key here")
		return "", false
	}
	return id, true
}

// own returns the desktop's live share for the token.
func (s *shareStore) own(w http.ResponseWriter, req *http.Request, device string) *share {
	s.mu.Lock()
	sh := s.shares[req.PathValue("token")]
	s.mu.Unlock()
	if sh == nil || sh.deviceID != device {
		writeShareError(w, http.StatusGone, "gone", "the link expired or was taken back")
		return nil
	}
	return sh
}

func (s *shareStore) create(w http.ResponseWriter, req *http.Request) {
	device, ok := s.desktop(w, req)
	if !ok {
		return
	}
	var meta shareMeta
	if err := json.NewDecoder(io.LimitReader(req.Body, shareMaxMetaRequest)).Decode(&meta); err != nil {
		writeShareError(w, http.StatusBadRequest, "bad_request", "unreadable share: "+err.Error())
		return
	}
	switch {
	case meta.BundleID == "" || meta.Size <= 0:
		writeShareError(w, http.StatusBadRequest, "bad_request", "bundleId and size are required")
		return
	case meta.Size > shareMaxSize:
		writeShareError(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("上限 %d MB", shareMaxSize>>20))
		return
	case meta.IconSize < 0 || meta.IconSize > shareMaxIcon:
		meta.IconSize = 0
	}
	now := s.now()
	sh := &share{
		token: randomHex(16), deviceID: device, meta: meta, expires: now.Add(shareTTL),
		queue: make(chan *shareFetch, shareQueueSize), gone: make(chan struct{}),
		pending: map[string]*shareFetch{},
	}
	s.mu.Lock()
	n := 0
	for _, other := range s.shares {
		if other.deviceID == device {
			n++
		}
	}
	if n >= shareMaxPerDesktop {
		s.mu.Unlock()
		writeShareError(w, http.StatusTooManyRequests, "too_many", fmt.Sprintf("最多同时 %d 个安装链接", shareMaxPerDesktop))
		return
	}
	s.shares[sh.token] = sh
	s.mu.Unlock()
	slog.Info("[share] created", "device", device, "token", sh.token[:8], "bundle", meta.BundleID, "size", meta.Size)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{
		"token":     sh.token,
		"url":       s.base + "/i/" + sh.token,
		"expiresAt": sh.expires.UTC().Format(time.RFC3339),
	})
}

func (s *shareStore) remove(sh *share, why string) {
	s.mu.Lock()
	if sh.closed {
		s.mu.Unlock()
		return
	}
	sh.closed = true
	delete(s.shares, sh.token)
	pending := sh.pending
	sh.pending = map[string]*shareFetch{}
	s.mu.Unlock()
	close(sh.gone)
	for _, f := range pending {
		f.pr.CloseWithError(errors.New("link gone"))
	}
	slog.Info("[share] removed", "token", sh.token[:8], "why", why)
}

func (s *shareStore) delete(w http.ResponseWriter, req *http.Request) {
	device, ok := s.desktop(w, req)
	if !ok {
		return
	}
	if sh := s.own(w, req, device); sh != nil {
		s.remove(sh, "deleted")
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *shareStore) wait(w http.ResponseWriter, req *http.Request) {
	device, ok := s.desktop(w, req)
	if !ok {
		return
	}
	sh := s.own(w, req, device)
	if sh == nil {
		return
	}
	s.mu.Lock()
	sh.waiting++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		sh.waiting--
		sh.lastSeen = s.now()
		s.mu.Unlock()
	}()
	timer := time.NewTimer(shareWaitHold)
	defer timer.Stop()
	for {
		select {
		case f := <-sh.queue:
			select {
			case <-f.cancelled:
				continue // the phone gave up before the desktop came
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": f.id, "kind": f.kind, "start": f.start, "end": f.end})
			return
		case <-timer.C:
			w.WriteHeader(http.StatusNoContent)
			return
		case <-sh.gone:
			writeShareError(w, http.StatusGone, "gone", "the link expired or was taken back")
			return
		case <-req.Context().Done():
			return
		}
	}
}

func (s *shareStore) data(w http.ResponseWriter, req *http.Request) {
	device, ok := s.desktop(w, req)
	if !ok {
		return
	}
	sh := s.own(w, req, device)
	if sh == nil {
		return
	}
	s.mu.Lock()
	f := sh.pending[req.PathValue("id")]
	if f != nil {
		delete(sh.pending, f.id) // taken: a second post for the same range finds nothing
	}
	s.mu.Unlock()
	if f == nil {
		writeShareError(w, http.StatusNotFound, "not_found", "nobody is waiting for this range any more")
		return
	}
	want := f.end - f.start + 1
	if req.ContentLength >= 0 && req.ContentLength != want {
		writeShareError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("want %d bytes, got %d", want, req.ContentLength))
		return
	}
	close(f.accepted)
	n, err := io.Copy(f.pw, io.LimitReader(req.Body, want))
	if err == nil && n != want {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		f.pw.CloseWithError(err)
		writeShareError(w, http.StatusBadGateway, "broken", "the phone did not take it all: "+err.Error())
		return
	}
	f.pw.Close()
	w.WriteHeader(http.StatusOK)
}

// phone finds a live share for the /i/ routes.
func (s *shareStore) phone(token string) *share {
	s.mu.Lock()
	defer s.mu.Unlock()
	sh := s.shares[token]
	if sh == nil || sh.closed || s.now().After(sh.expires) {
		return nil
	}
	return sh
}

func (s *shareStore) linkURL(sh *share) string { return s.base + "/i/" + sh.token }

// info is the status for the phone app's install card (always JSON).
func (s *shareStore) info(w http.ResponseWriter, req *http.Request) {
	req.Header.Set("Accept", "application/json")
	s.status(w, req)
}

func (s *shareStore) status(w http.ResponseWriter, req *http.Request) {
	sh := s.phone(req.PathValue("token"))
	wantsJSON := strings.Contains(req.Header.Get("Accept"), "application/json")
	if sh == nil {
		if wantsJSON {
			writeShareError(w, http.StatusNotFound, "not_found", "no such install link")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, sharePage("安装链接已失效", "链接过期了，或者已经被收回。请在 Mac 上重新发一个。", ""))
		return
	}
	s.mu.Lock()
	online := sh.waiting > 0 || s.now().Sub(sh.lastSeen) < shareOnlineGrace
	var transfer map[string]any
	if t := sh.transfer; t != nil {
		transfer = map[string]any{
			"startedAt": t.StartedAt.UTC().Format(time.RFC3339),
			"updatedAt": t.UpdatedAt.UTC().Format(time.RFC3339),
			"sent":      t.Sent,
			"done":      t.Done,
		}
	}
	s.mu.Unlock()
	if wantsJSON {
		body := map[string]any{
			"title": sh.meta.Title, "version": sh.meta.Version, "build": sh.meta.Build,
			"size": sh.meta.Size, "expiresAt": sh.expires.UTC().Format(time.RFC3339),
			"online": online, "icon": sh.meta.IconSize > 0,
		}
		if transfer != nil {
			body["transfer"] = transfer
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(body)
		return
	}
	install := "itms-services://?action=download-manifest&url=" + url.QueryEscape(s.linkURL(sh)+"/manifest.plist")
	detail := fmt.Sprintf("版本 %s (%s) · %.1f MB · %d 分钟内有效", sh.meta.Version, sh.meta.Build,
		float64(sh.meta.Size)/(1<<20), int(time.Until(sh.expires).Minutes()+0.5))
	if !online {
		detail += "<br>Mac 现在不在线，它在线时才能装"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprint(w, sharePage(html.EscapeString(sh.meta.Title), detail, install))
}

func sharePage(title, detail, install string) string {
	button := ""
	if install != "" {
		button = `<a class="b" href="` + html.EscapeString(install) + `">安装</a>`
	}
	return `<!doctype html><html lang="zh"><head><meta charset="utf-8">` +
		`<meta name="viewport" content="width=device-width,initial-scale=1"><title>` + title + `</title>` +
		`<style>body{font:17px -apple-system,sans-serif;margin:0;padding:48px 24px;text-align:center;color:#111}` +
		`@media(prefers-color-scheme:dark){body{background:#000;color:#eee}}h1{font-size:24px;margin:0 0 8px}` +
		`p{color:#888;margin:0 0 32px;line-height:1.5}.b{display:inline-block;padding:12px 40px;border-radius:24px;` +
		`background:#0a84ff;color:#fff;text-decoration:none;font-weight:600}</style></head><body>` +
		`<h1>` + title + `</h1><p>` + detail + `</p>` + button + `</body></html>`
}

func xmlEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '&':
			b.WriteString("&amp;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (s *shareStore) manifest(w http.ResponseWriter, req *http.Request) {
	sh := s.phone(req.PathValue("token"))
	if sh == nil {
		http.NotFound(w, req)
		return
	}
	link := s.linkURL(sh)
	asset := func(kind, u string) string {
		return `<dict><key>kind</key><string>` + kind + `</string><key>url</key><string>` + xmlEscape(u) + `</string></dict>`
	}
	assets := asset("software-package", link+"/app.ipa")
	if sh.meta.IconSize > 0 {
		assets += asset("display-image", link+"/icon.png") + asset("full-size-image", link+"/icon.png")
	}
	version := sh.meta.Version
	if version == "" {
		version = sh.meta.Build
	}
	title := sh.meta.Title
	if title == "" {
		title = sh.meta.BundleID
	}
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>`+"\n"+
		`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">`+"\n"+
		`<plist version="1.0"><dict><key>items</key><array><dict><key>assets</key><array>`+assets+`</array>`+
		`<key>metadata</key><dict><key>bundle-identifier</key><string>`+xmlEscape(sh.meta.BundleID)+`</string>`+
		`<key>bundle-version</key><string>`+xmlEscape(version)+`</string>`+
		`<key>kind</key><string>software</string><key>title</key><string>`+xmlEscape(title)+`</string>`+
		`</dict></dict></array></dict></plist>`+"\n")
}

// parseRange reads a single "bytes=a-b" range against size; ok=false means the header is
// absent or unusable and the whole file is sent.
func parseRange(h string, size int64) (start, end int64, partial bool, valid bool) {
	if h == "" {
		return 0, size - 1, false, true
	}
	spec, found := strings.CutPrefix(h, "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, size - 1, false, true // unsupported forms: send everything
	}
	a, b, _ := strings.Cut(spec, "-")
	switch {
	case a == "": // suffix: last b bytes
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false, false
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true, true
	default:
		s, err := strconv.ParseInt(a, 10, 64)
		if err != nil || s < 0 || s >= size {
			return 0, 0, false, false
		}
		e := size - 1
		if b != "" {
			if e2, err := strconv.ParseInt(b, 10, 64); err == nil && e2 >= s {
				e = min(e2, size-1)
			} else {
				return 0, 0, false, false
			}
		}
		return s, e, true, true
	}
}

func (s *shareStore) ipa(w http.ResponseWriter, req *http.Request) {
	sh := s.phone(req.PathValue("token"))
	if sh == nil {
		http.NotFound(w, req)
		return
	}
	s.serveFile(w, req, sh, "ipa", sh.meta.Size, "application/octet-stream")
}

func (s *shareStore) icon(w http.ResponseWriter, req *http.Request) {
	sh := s.phone(req.PathValue("token"))
	if sh == nil || sh.meta.IconSize <= 0 {
		http.NotFound(w, req)
		return
	}
	s.serveFile(w, req, sh, "icon", sh.meta.IconSize, "image/png")
}

type countingWriter struct {
	w     io.Writer
	count func(int)
}

func (c countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		c.count(n)
	}
	return n, err
}

func (s *shareStore) serveFile(w http.ResponseWriter, req *http.Request, sh *share, kind string, size int64, ctype string) {
	start, end, partial, valid := parseRange(req.Header.Get("Range"), size)
	w.Header().Set("Accept-Ranges", "bytes")
	if !valid {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	status := http.StatusOK
	if partial {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
		status = http.StatusPartialContent
	}
	if req.Method == http.MethodHead {
		w.WriteHeader(status)
		return
	}
	pr, pw := io.Pipe()
	f := &shareFetch{id: randomHex(8), kind: kind, start: start, end: end,
		accepted: make(chan struct{}), cancelled: make(chan struct{}), pr: pr, pw: pw}
	s.mu.Lock()
	if sh.closed {
		s.mu.Unlock()
		http.Error(w, "link gone", http.StatusGone)
		return
	}
	sh.pending[f.id] = f
	s.mu.Unlock()
	defer func() {
		close(f.cancelled)
		s.mu.Lock()
		delete(sh.pending, f.id)
		s.mu.Unlock()
		pr.Close()
	}()
	select {
	case sh.queue <- f:
	default:
		http.Error(w, "too many requests waiting", http.StatusServiceUnavailable)
		return
	}
	timer := time.NewTimer(shareFetchTimeout)
	defer timer.Stop()
	select {
	case <-f.accepted:
	case <-timer.C:
		http.Error(w, "the Mac did not answer (offline?)", http.StatusGatewayTimeout)
		return
	case <-sh.gone:
		http.Error(w, "link gone", http.StatusGone)
		return
	case <-req.Context().Done():
		return
	}
	if kind == "ipa" {
		s.mu.Lock()
		now := s.now()
		if sh.transfer == nil {
			sh.transfer = &shareTransfer{StartedAt: now}
		}
		sh.transfer.UpdatedAt = now
		s.mu.Unlock()
	}
	w.WriteHeader(status)
	out := io.Writer(w)
	if kind == "ipa" {
		out = countingWriter{w: w, count: func(n int) {
			s.mu.Lock()
			sh.transfer.Sent = min(sh.transfer.Sent+int64(n), size)
			sh.transfer.UpdatedAt = s.now()
			s.mu.Unlock()
		}}
	}
	n, err := io.Copy(out, pr)
	if kind == "ipa" && err == nil && n == end-start+1 && end == size-1 {
		s.mu.Lock()
		if sh.transfer.Sent >= size {
			sh.transfer.Done = true
		}
		s.mu.Unlock()
	}
	if err != nil {
		slog.Info("[share] transfer broke", "token", sh.token[:8], "kind", kind, "range", fmt.Sprintf("%d-%d", start, end), "sent", n, "err", err)
	}
}

// janitor drops expired links.
func (s *shareStore) janitor(stop <-chan struct{}) {
	t := time.NewTicker(shareJanitorEvery)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		now := s.now()
		var expired []*share
		s.mu.Lock()
		for _, sh := range s.shares {
			if now.After(sh.expires) {
				expired = append(expired, sh)
			}
		}
		s.mu.Unlock()
		for _, sh := range expired {
			s.remove(sh, "expired")
		}
	}
}

func (s *shareStore) register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/shares", s.create)
	mux.HandleFunc("GET /v1/shares/{token}/wait", s.wait)
	mux.HandleFunc("POST /v1/shares/{token}/data/{id}", s.data)
	mux.HandleFunc("DELETE /v1/shares/{token}", s.delete)
	mux.HandleFunc("GET /i/{token}", s.status)
	mux.HandleFunc("GET /i/{token}/info", s.info)
	mux.HandleFunc("GET /i/{token}/manifest.plist", s.manifest)
	mux.HandleFunc("GET /i/{token}/app.ipa", s.ipa)
	mux.HandleFunc("GET /i/{token}/icon.png", s.icon)
}
