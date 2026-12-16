// Copyright 2026 hello-keith. Licensed under Apache-2.0. See LICENSE.

package client

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/straddle-build/straddle-cli/internal/config"
)

var redirectProofBytes = []byte("%PDF-1.4\n\x00\xff\r\n--not-a-boundary\r\nredirect-marker-7f3a\n%%EOF\n")

func newRedirectTestClient(t *testing.T, baseURL, authHeader string) *Client {
	t.Helper()
	c := New(&config.Config{
		BaseURL:       baseURL,
		AuthHeaderVal: authHeader,
	}, 5*time.Second, 0)
	c.NoCache = true
	return c
}

func newUploadForm(t *testing.T) MultipartForm {
	t.Helper()
	path := filepath.Join(t.TempDir(), "proof.pdf")
	if err := os.WriteFile(path, redirectProofBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return MultipartForm{Files: []FormFile{{
		Field:       "File",
		Path:        path,
		FileName:    "proof.pdf",
		ContentType: "application/pdf",
	}}}
}

type capturedUpload struct {
	method         string
	authorization  string
	idempotencyKey string
	contentType    string
	contentLength  int64
	field          string
	fileName       string
	partType       string
	body           []byte
}

func readCapturedUpload(t *testing.T, r *http.Request) capturedUpload {
	t.Helper()
	c := capturedUpload{
		method:         r.Method,
		authorization:  r.Header.Get("Authorization"),
		idempotencyKey: r.Header.Get("Idempotency-Key"),
		contentType:    r.Header.Get("Content-Type"),
		contentLength:  r.ContentLength,
	}
	if mediaType, _, _ := mime.ParseMediaType(c.contentType); mediaType == "multipart/form-data" {
		reader, err := r.MultipartReader()
		if err != nil {
			t.Errorf("MultipartReader: %v", err)
			return c
		}
		for {
			part, err := reader.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Errorf("NextPart: %v", err)
				break
			}
			c.field = part.FormName()
			c.fileName = part.FileName()
			c.partType = part.Header.Get("Content-Type")
			c.body, _ = io.ReadAll(part)
		}
		return c
	}
	c.body, _ = io.ReadAll(r.Body)
	return c
}

func TestMultipartUploadRedirectReplaysBody(t *testing.T) {
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			opened := trackOpenedFormFiles(t)
			var mu sync.Mutex
			var firstAuth, firstKey, firstContentType string
			var got capturedUpload
			var targetHits atomic.Int32

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/charges/x/authorization" {
					mu.Lock()
					firstAuth = r.Header.Get("Authorization")
					firstKey = r.Header.Get("Idempotency-Key")
					firstContentType = r.Header.Get("Content-Type")
					mu.Unlock()
					_, _ = io.Copy(io.Discard, r.Body)
					http.Redirect(w, r, "/v1/charges/x/authorization/finalize", code)
					return
				}
				targetHits.Add(1)
				captured := readCapturedUpload(t, r)
				mu.Lock()
				got = captured
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			t.Cleanup(server.Close)

			c := newRedirectTestClient(t, server.URL, "Bearer proof-secret")
			form := newUploadForm(t)

			data, status, err := c.DoWithValues(http.MethodPost, "/v1/charges/x/authorization", nil, form, nil)
			if err != nil {
				t.Fatalf("upload after %d: %v", code, err)
			}
			if status != http.StatusCreated {
				t.Fatalf("status = %d, want %d", status, http.StatusCreated)
			}
			if !bytes.Equal(data, []byte(`{"ok":true}`)) {
				t.Fatalf("response body = %s, want {\"ok\":true}", data)
			}
			if targetHits.Load() != 1 {
				t.Fatalf("target received %d requests, want 1", targetHits.Load())
			}

			mu.Lock()
			defer mu.Unlock()
			if got.method != http.MethodPost {
				t.Fatalf("target method = %q, want POST", got.method)
			}
			if got.authorization != "Bearer proof-secret" || firstAuth != "Bearer proof-secret" {
				t.Fatalf("same-origin Authorization = (%q, %q), want Bearer proof-secret", firstAuth, got.authorization)
			}
			if got.idempotencyKey == "" || got.idempotencyKey != firstKey {
				t.Fatalf("Idempotency-Key = %q, want %q", got.idempotencyKey, firstKey)
			}
			if got.contentType != firstContentType {
				t.Fatalf("redirected Content-Type = %q, want %q", got.contentType, firstContentType)
			}
			if got.field != "File" || got.fileName != "proof.pdf" || got.partType != "application/pdf" {
				t.Fatalf("target part = (%q, %q, %q), want (File, proof.pdf, application/pdf)", got.field, got.fileName, got.partType)
			}
			if !bytes.Equal(got.body, redirectProofBytes) {
				t.Fatalf("replayed bytes = %q, want %q", got.body, redirectProofBytes)
			}
			requireAllClosed(t, opened(), 2)
		})
	}
}

func TestMutatingRedirectToBodylessGETIsRefused(t *testing.T) {
	t.Run("multipart POST", func(t *testing.T) {
		for _, code := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther} {
			t.Run(http.StatusText(code), func(t *testing.T) {
				opened := trackOpenedFormFiles(t)
				var sourceHits, targetHits atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/v1/charges/x/authorization" {
						sourceHits.Add(1)
						_, _ = io.Copy(io.Discard, r.Body)
						http.Redirect(w, r, "/v1/charges/x/authorization/finalize", code)
						return
					}
					targetHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`{"ok":true}`))
				}))
				t.Cleanup(server.Close)

				c := newRedirectTestClient(t, server.URL, "")
				form := newUploadForm(t)

				data, status, err := c.DoWithValues(http.MethodPost, "/v1/charges/x/authorization", nil, form, nil)
				if err == nil {
					t.Fatalf("upload after %d succeeded (status %d, body %s), want refused-redirect error", code, status, data)
				}
				if !strings.Contains(err.Error(), "refused") || !strings.Contains(err.Error(), "GET") {
					t.Fatalf("error = %v, want refused-redirect message naming GET rewrite", err)
				}
				if targetHits.Load() != 0 {
					t.Fatalf("target received %d requests, want 0", targetHits.Load())
				}
				if sourceHits.Load() != 1 {
					t.Fatalf("source received %d requests, want 1 (must not retry refused redirect)", sourceHits.Load())
				}
				requireAllClosed(t, opened(), 1)
			})
		}
	})

	t.Run("JSON POST and DELETE", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			method string
			body   any
		}{
			{name: "JSON POST", method: http.MethodPost, body: map[string]any{"amount": 100}},
			{name: "DELETE", method: http.MethodDelete, body: nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var sourceHits, targetHits atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/v1/charges" {
						sourceHits.Add(1)
						_, _ = io.Copy(io.Discard, r.Body)
						http.Redirect(w, r, "/v1/charges/list", http.StatusFound)
						return
					}
					targetHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[]}`))
				}))
				t.Cleanup(server.Close)

				c := newRedirectTestClient(t, server.URL, "")
				_, _, err := c.DoWithValues(tc.method, "/v1/charges", nil, tc.body, nil)
				if err == nil {
					t.Fatalf("%s after 302 succeeded, want refused-redirect error", tc.method)
				}
				if targetHits.Load() != 0 {
					t.Fatalf("target received %d requests, want 0", targetHits.Load())
				}
				if sourceHits.Load() != 1 {
					t.Fatalf("source received %d requests, want 1", sourceHits.Load())
				}
			})
		}
	})

	t.Run("multipart POST 307 then 302", func(t *testing.T) {
		opened := trackOpenedFormFiles(t)
		var finalHits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/hop0":
				_, _ = io.Copy(io.Discard, r.Body)
				http.Redirect(w, r, "/hop1", http.StatusTemporaryRedirect)
			case "/hop1":
				_, _ = io.Copy(io.Discard, r.Body)
				http.Redirect(w, r, "/hop2", http.StatusFound)
			default:
				finalHits.Add(1)
				w.WriteHeader(http.StatusOK)
			}
		}))
		t.Cleanup(server.Close)

		c := newRedirectTestClient(t, server.URL, "")
		form := newUploadForm(t)

		if _, _, err := c.DoWithValues(http.MethodPost, "/hop0", nil, form, nil); err == nil {
			t.Fatal("POST 307 -> 302 succeeded, want refused-redirect error")
		}
		if finalHits.Load() != 0 {
			t.Fatalf("final target received %d requests, want 0", finalHits.Load())
		}
		requireAllClosed(t, opened(), 2)
	})
}

func TestUnfollowed3xxNotTreatedAsSuccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		code   int
		isForm bool
	}{
		{name: "307 no Location multipart", method: http.MethodPost, code: http.StatusTemporaryRedirect, isForm: true},
		{name: "308 no Location multipart", method: http.MethodPost, code: http.StatusPermanentRedirect, isForm: true},
		{name: "300 Multiple Choices multipart", method: http.MethodPost, code: http.StatusMultipleChoices, isForm: true},
		{name: "307 no Location GET", method: http.MethodGet, code: http.StatusTemporaryRedirect, isForm: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opened func() []*os.File
			var body any
			if tc.isForm {
				opened = trackOpenedFormFiles(t)
				body = newUploadForm(t)
			}
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte("<html>moved</html>"))
			}))
			t.Cleanup(server.Close)

			c := newRedirectTestClient(t, server.URL, "")
			data, status, err := c.DoWithValues(tc.method, "/v1/charges/x/authorization", nil, body, nil)
			if err == nil {
				t.Fatalf("unfollowed %d succeeded (status %d, body %q), want *APIError", tc.code, status, data)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("error type = %T (%v), want *APIError", err, err)
			}
			if apiErr.StatusCode != tc.code {
				t.Fatalf("APIError.StatusCode = %d, want %d", apiErr.StatusCode, tc.code)
			}
			if hits.Load() != 1 {
				t.Fatalf("server hits = %d, want 1", hits.Load())
			}
			if opened != nil {
				requireAllClosed(t, opened(), 1)
			}
		})
	}
}

func TestMultipartUploadCrossOriginRedirectStripsCredentials(t *testing.T) {
	t.Run("307 to different port strips Authorization and replays body", func(t *testing.T) {
		opened := trackOpenedFormFiles(t)
		var mu sync.Mutex
		var targetGot capturedUpload
		credentials := map[string]string{"Cookie": "session=example", "X-API-Key": "example", "Proxy-Authorization": "Basic example", "X-Partner-Token": "example"}

		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for key := range credentials {
				if r.Header.Get(key) != "" {
					t.Errorf("cross-origin target received %s", key)
				}
			}
			if r.Header.Get(idempotencyKeyHeader) == "" {
				t.Error("cross-origin replay missing idempotency key")
			}
			captured := readCapturedUpload(t, r)
			mu.Lock()
			targetGot = captured
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(target.Close)

		var sourceAuth string
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for key, value := range credentials {
				if r.Header.Get(key) != value {
					t.Errorf("source missing %s", key)
				}
			}
			mu.Lock()
			sourceAuth = r.Header.Get("Authorization")
			mu.Unlock()
			_, _ = io.Copy(io.Discard, r.Body)
			http.Redirect(w, r, target.URL+"/upload", http.StatusTemporaryRedirect)
		}))
		t.Cleanup(source.Close)

		c := newRedirectTestClient(t, source.URL, "Bearer top-secret-token")
		form := newUploadForm(t)

		data, status, err := c.DoWithValues(http.MethodPost, "/v1/charges/x/authorization", nil, form, credentials)
		if err != nil {
			t.Fatalf("cross-origin 307 upload: %v", err)
		}
		if status != http.StatusCreated || !bytes.Equal(data, []byte(`{"ok":true}`)) {
			t.Fatalf("result = (%d, %s), want (201, {\"ok\":true})", status, data)
		}

		mu.Lock()
		defer mu.Unlock()
		if sourceAuth != "Bearer top-secret-token" {
			t.Fatalf("source Authorization = %q, want Bearer top-secret-token", sourceAuth)
		}
		if targetGot.authorization != "" {
			t.Fatalf("cross-origin target leaked Authorization = %q, want empty", targetGot.authorization)
		}
		if !bytes.Equal(targetGot.body, redirectProofBytes) {
			t.Fatalf("cross-origin target body = %q, want %q", targetGot.body, redirectProofBytes)
		}
		requireAllClosed(t, opened(), 2)
	})

	t.Run("subdomain and cross-host bounce strip copied Authorization", func(t *testing.T) {
		c := newRedirectTestClient(t, "https://api.straddle.com", "Bearer secret123")

		cases := []struct {
			name string
			via  []string
			to   string
		}{
			{
				name: "subdomain",
				via:  []string{"https://api.straddle.com/v1/charges/x/authorization"},
				to:   "https://sub.api.straddle.com/upload",
			},
			{
				name: "different port on same host",
				via:  []string{"https://api.straddle.com/v1/charges/x/authorization"},
				to:   "https://api.straddle.com:8443/upload",
			},
			{
				name: "bounce through foreign host back to origin",
				via: []string{
					"https://api.straddle.com/v1/charges/x/authorization",
					"https://evil.example/bounce",
				},
				to: "https://api.straddle.com/v1/charges/x/authorization",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var viaReqs []*http.Request
				for _, u := range tc.via {
					r, err := http.NewRequest(http.MethodPost, u, nil)
					if err != nil {
						t.Fatal(err)
					}
					viaReqs = append(viaReqs, r)
				}
				target, err := http.NewRequest(http.MethodPost, tc.to, nil)
				if err != nil {
					t.Fatal(err)
				}
				target.Header.Set("Authorization", "Bearer secret123")

				if err := c.HTTPClient.CheckRedirect(target, viaReqs); err != nil {
					t.Fatalf("CheckRedirect() error = %v", err)
				}
				if got := target.Header.Get("Authorization"); got != "" {
					t.Fatalf("Authorization = %q, want empty", got)
				}
			})
		}
	})
}

func TestMultipartUploadRedirectLoopClosesFilesAndDoesNotRetry(t *testing.T) {
	opened := trackOpenedFormFiles(t)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		http.Redirect(w, r, "/loop", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)

	c := newRedirectTestClient(t, server.URL, "")
	form := newUploadForm(t)

	_, _, err := c.DoWithValues(http.MethodPost, "/loop", nil, form, nil)
	if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Fatalf("error = %v, want stopped after 10 redirects", err)
	}
	if hits.Load() != 10 {
		t.Fatalf("server hits = %d, want 10 (must not retry redirect loop)", hits.Load())
	}
	requireAllClosed(t, opened(), 11)
}

func TestRedirectHappyPathsUnchanged(t *testing.T) {
	t.Run("GET follows 302", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/old" {
				http.Redirect(w, r, "/new", http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"moved":true}`))
		}))
		t.Cleanup(server.Close)

		c := newRedirectTestClient(t, server.URL, "")
		data, err := c.Get("/old", nil)
		if err != nil {
			t.Fatalf("GET after 302: %v", err)
		}
		if !bytes.Equal(data, []byte(`{"moved":true}`)) {
			t.Fatalf("body = %s, want {\"moved\":true}", data)
		}
	})

	t.Run("JSON POST replays on 307", func(t *testing.T) {
		var mu sync.Mutex
		var gotMethod string
		var gotBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/charges" {
				_, _ = io.Copy(io.Discard, r.Body)
				http.Redirect(w, r, "/v1/charges/finalize", http.StatusTemporaryRedirect)
				return
			}
			mu.Lock()
			gotMethod = r.Method
			gotBody, _ = io.ReadAll(r.Body)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(server.Close)

		c := newRedirectTestClient(t, server.URL, "")
		data, status, err := c.DoWithValues(http.MethodPost, "/v1/charges", nil, map[string]any{"amount": 100}, nil)
		if err != nil || status != http.StatusCreated || !bytes.Equal(data, []byte(`{"ok":true}`)) {
			t.Fatalf("JSON POST after 307 = (%d, %s, %v)", status, data, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if gotMethod != http.MethodPost || !bytes.Equal(gotBody, []byte(`{"amount":100}`)) {
			t.Fatalf("target saw (%q, %s), want (POST, {\"amount\":100})", gotMethod, gotBody)
		}
	})
}

func TestUploadRedirectRefusesDowngrade(t *testing.T) {
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var sources, targets atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targets.Add(1) }))
			defer target.Close()
			source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sources.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				http.Redirect(w, r, target.URL, code)
			}))
			defer source.Close()
			c := newRedirectTestClient(t, source.URL, "")
			c.HTTPClient.Transport = source.Client().Transport
			_, _, err := c.DoWithValues(http.MethodPost, "/upload", nil, newUploadForm(t), nil)
			if err == nil || !strings.Contains(err.Error(), "HTTPS to HTTP") || sources.Load() != 1 || targets.Load() != 0 {
				t.Fatalf("err=%v, TLS requests=%d, plaintext requests=%d; want refused downgrade, 1, 0", err, sources.Load(), targets.Load())
			}
		})
	}
}

func TestUploadRedirectSizeChangeStopsRetry(t *testing.T) {
	form := newUploadForm(t)
	var sources, targets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/target" {
			targets.Add(1)
			return
		}
		sources.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		if err := os.Truncate(form.Files[0].Path, 1); err != nil {
			t.Error(err)
		}
		http.Redirect(w, r, "/target", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	c := newRedirectTestClient(t, server.URL, "")
	_, _, err := c.DoWithValues(http.MethodPost, "/upload", nil, form, nil)
	if err == nil || !strings.Contains(err.Error(), "size changed") || sources.Load() != 1 || targets.Load() != 0 {
		t.Fatalf("err=%v, source=%d, target=%d; want size mismatch, 1, 0", err, sources.Load(), targets.Load())
	}
}

func TestRedirectCredentialOrigin(t *testing.T) {
	c := newRedirectTestClient(t, "", "Bearer example")
	for _, tc := range []struct {
		from, to string
		allowed  bool
	}{
		{"https://api.straddle.com", "https://API.straddle.com:443", true},
		{"http://api.straddle.com", "http://api.straddle.com:80", true},
		{"http://api.straddle.com", "https://api.straddle.com", false},
		{"https://[fe80::1%25eth0]", "https://[fe80:0::1%25eth0]:443", true},
		{"https://[fe80::1%25eth0]", "https://[fe80::1%25ETH0]", false},
		{"https://[::1]", "https://[::2]", false},
	} {
		from := httptest.NewRequest(http.MethodGet, tc.from, nil)
		to := httptest.NewRequest(http.MethodGet, tc.to, nil)
		to.Header.Set("Authorization", "Bearer example")
		if err := c.HTTPClient.CheckRedirect(to, []*http.Request{from}); err != nil {
			t.Fatal(err)
		}
		if got := to.Header.Get("Authorization") != ""; got != tc.allowed {
			t.Errorf("%s -> %s: forwarded auth=%t, want %t", tc.from, tc.to, got, tc.allowed)
		}
	}
}
