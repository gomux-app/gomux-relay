package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const shareTestKey = "0123456789abcdef0123456789abcdef-key"

func newShareServer(t *testing.T) (*httptest.Server, *relay) {
	t.Helper()
	r := newRelay()
	if _, err := r.keys.check("mac1", shareTestKey); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(setupMux(r))
	t.Cleanup(srv.Close)
	r.shares.base = srv.URL
	return srv, r
}

func desktopReq(t *testing.T, method, url string, body io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-GoMux-Device", "mac1")
	req.Header.Set("X-GoMux-Key", shareTestKey)
	return req
}

func createShare(t *testing.T, srv *httptest.Server, meta shareMeta) (token, link string) {
	t.Helper()
	b, _ := json.Marshal(meta)
	resp, err := http.DefaultClient.Do(desktopReq(t, "POST", srv.URL+"/v1/shares", bytes.NewReader(b)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	var out struct{ Token, URL, ExpiresAt string }
	json.NewDecoder(resp.Body).Decode(&out)
	if len(out.Token) != 32 || out.URL != srv.URL+"/i/"+out.Token {
		t.Fatalf("create reply %+v", out)
	}
	if _, err := time.Parse(time.RFC3339, out.ExpiresAt); err != nil {
		t.Fatalf("expiresAt %q", out.ExpiresAt)
	}
	return out.Token, out.URL
}

// serveDesktop plays the desktop's Serve loop: wait, then post the asked range.
func serveDesktop(t *testing.T, srv *httptest.Server, token string, files map[string][]byte, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		default:
		}
		resp, err := http.DefaultClient.Do(desktopReq(t, "GET", srv.URL+"/v1/shares/"+token+"/wait", nil))
		if err != nil {
			return
		}
		if resp.StatusCode == 204 {
			resp.Body.Close()
			continue
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			return
		}
		var f struct {
			ID, Kind   string
			Start, End int64
		}
		json.NewDecoder(resp.Body).Decode(&f)
		resp.Body.Close()
		go func() {
			chunk := files[f.Kind][f.Start : f.End+1]
			r, err := http.DefaultClient.Do(desktopReq(t, "POST", srv.URL+"/v1/shares/"+token+"/data/"+f.ID, bytes.NewReader(chunk)))
			if err == nil {
				r.Body.Close()
			}
		}()
	}
}

func TestShareRoundTrip(t *testing.T) {
	srv, _ := newShareServer(t)
	ipa := bytes.Repeat([]byte("0123456789"), 100_000) // 1 MB
	icon := []byte("\x89PNG fake icon")
	token, link := createShare(t, srv, shareMeta{BundleID: "dev.test.app", Version: "1.2", Build: "7",
		Title: "Test & <App>", Size: int64(len(ipa)), IconSize: int64(len(icon))})

	// Before the desktop polls: not online, no transfer yet.
	status := func() map[string]any {
		req, _ := http.NewRequest("GET", link, nil)
		req.Header.Set("Accept", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		json.NewDecoder(resp.Body).Decode(&m)
		return m
	}
	if m := status(); m["online"] != false || m["icon"] != true || m["title"] != "Test & <App>" || m["size"] != float64(len(ipa)) || m["transfer"] != nil {
		t.Fatalf("status before: %v", m)
	}

	stop := make(chan struct{})
	defer close(stop)
	go serveDesktop(t, srv, token, map[string][]byte{"ipa": ipa, "icon": icon}, stop)
	time.Sleep(100 * time.Millisecond)
	if m := status(); m["online"] != true {
		t.Fatalf("status while polling: %v", m)
	}
	// The phone app's card reads <link>/info without asking for JSON.
	if resp, err := http.Get(link + "/info"); err != nil || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("info: %v %v", err, resp.Header)
	} else {
		resp.Body.Close()
	}

	// Manifest names the ipa and the icon, escaped.
	resp, _ := http.Get(link + "/manifest.plist")
	man, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{link + "/app.ipa", link + "/icon.png", "dev.test.app", "Test &amp; &lt;App&gt;", "<string>1.2</string>"} {
		if !strings.Contains(string(man), want) {
			t.Fatalf("manifest lacks %q:\n%s", want, man)
		}
	}

	// HEAD answers from the metadata.
	req, _ := http.NewRequest("HEAD", link+"/app.ipa", nil)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.ContentLength != int64(len(ipa)) || resp.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("HEAD: %d %d", resp.StatusCode, resp.ContentLength)
	}

	// A range, then the rest.
	req, _ = http.NewRequest("GET", link+"/app.ipa", nil)
	req.Header.Set("Range", "bytes=10-19")
	resp, _ = http.DefaultClient.Do(req)
	part, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 206 || string(part) != "0123456789" || resp.Header.Get("Content-Range") != fmt.Sprintf("bytes 10-19/%d", len(ipa)) {
		t.Fatalf("range: %d %q %s", resp.StatusCode, part, resp.Header.Get("Content-Range"))
	}
	resp, _ = http.Get(link + "/app.ipa")
	all, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(all, ipa) {
		t.Fatalf("full: %d %d bytes", resp.StatusCode, len(all))
	}
	m := status()
	tr, _ := m["transfer"].(map[string]any)
	if tr == nil || tr["done"] != true || tr["sent"] != float64(len(ipa)) {
		t.Fatalf("transfer after: %v", m)
	}

	resp, _ = http.Get(link + "/icon.png")
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, icon) || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("icon %q", got)
	}

	// The HTML page carries the itms-services button.
	resp, _ = http.Get(link)
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(page), "itms-services://?action=download-manifest&amp;url="+strings.ReplaceAll(strings.ReplaceAll(link, ":", "%3A"), "/", "%2F")) {
		t.Fatalf("page:\n%s", page)
	}

	// Delete: the link is gone for both sides.
	resp, _ = http.DefaultClient.Do(desktopReq(t, "DELETE", srv.URL+"/v1/shares/"+token, nil))
	resp.Body.Close()
	if resp.StatusCode != 204 {
		t.Fatalf("delete %d", resp.StatusCode)
	}
	resp, _ = http.DefaultClient.Do(desktopReq(t, "GET", srv.URL+"/v1/shares/"+token+"/wait", nil))
	resp.Body.Close()
	if resp.StatusCode != 410 {
		t.Fatalf("wait after delete %d", resp.StatusCode)
	}
	if m := status(); m["error"] != "not_found" {
		t.Fatalf("status after delete %v", m)
	}
}

func TestShareErrors(t *testing.T) {
	srv, r := newShareServer(t)
	post := func(device, key string, meta shareMeta) (int, map[string]string) {
		b, _ := json.Marshal(meta)
		req, _ := http.NewRequest("POST", srv.URL+"/v1/shares", bytes.NewReader(b))
		req.Header.Set("X-GoMux-Device", device)
		req.Header.Set("X-GoMux-Key", key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]string
		json.NewDecoder(resp.Body).Decode(&m)
		return resp.StatusCode, m
	}
	ok := shareMeta{BundleID: "a.b", Size: 10}
	if code, m := post("mac1", "wrong-key-wrong-key-wrong-key-wrong", ok); code != 401 || m["error"] != "unauthorized" {
		t.Fatalf("wrong key: %d %v", code, m)
	}
	// An unknown desktop is refused and NOT registered.
	if code, _ := post("mac2", shareTestKey, ok); code != 401 {
		t.Fatalf("unknown desktop: %d", code)
	}
	if r.keys.verify("mac2", shareTestKey) {
		t.Fatal("verify registered mac2")
	}
	if code, m := post("mac1", shareTestKey, shareMeta{BundleID: "a.b", Size: shareMaxSize + 1}); code != 413 || m["error"] != "too_large" || m["message"] == "" {
		t.Fatalf("too large: %d %v", code, m)
	}
	for i := 0; i < shareMaxPerDesktop; i++ {
		if code, _ := post("mac1", shareTestKey, ok); code != 201 {
			t.Fatalf("share %d: %d", i, code)
		}
	}
	if code, m := post("mac1", shareTestKey, ok); code != 429 || m["error"] != "too_many" {
		t.Fatalf("too many: %d %v", code, m)
	}
	r.shares.base = ""
	if code, m := post("mac1", shareTestKey, ok); code != 404 || m["error"] != "disabled" {
		t.Fatalf("disabled: %d %v", code, m)
	}
}

func TestShareDesktopOffline(t *testing.T) {
	srv, r := newShareServer(t)
	token, link := createShare(t, srv, shareMeta{BundleID: "a.b", Size: 10})
	_ = token
	// No desktop polling: the phone's fetch gives up when the link is taken back.
	done := make(chan int)
	go func() {
		resp, err := http.Get(link + "/app.ipa")
		if err != nil {
			done <- -1
			return
		}
		resp.Body.Close()
		done <- resp.StatusCode
	}()
	time.Sleep(100 * time.Millisecond)
	r.shares.mu.Lock()
	sh := r.shares.shares[token]
	r.shares.mu.Unlock()
	r.shares.remove(sh, "test")
	select {
	case code := <-done:
		if code != 410 {
			t.Fatalf("fetch after removal: %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fetch hung")
	}
}

func TestParseRange(t *testing.T) {
	for _, c := range []struct {
		h                string
		start, end       int64
		partial, isValid bool
	}{
		{"", 0, 99, false, true},
		{"bytes=0-9", 0, 9, true, true},
		{"bytes=90-", 90, 99, true, true},
		{"bytes=-10", 90, 99, true, true},
		{"bytes=50-500", 50, 99, true, true},
		{"bytes=100-", 0, 0, false, false},
		{"bytes=0-1,5-6", 0, 99, false, true},
	} {
		s, e, p, v := parseRange(c.h, 100)
		if s != c.start || e != c.end || p != c.partial || v != c.isValid {
			t.Errorf("%q → %d-%d %v %v", c.h, s, e, p, v)
		}
	}
}
