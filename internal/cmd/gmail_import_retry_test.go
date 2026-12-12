package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/gmail/v1"
	gapi "google.golang.org/api/googleapi"

	gogapi "github.com/openclaw/gogcli/internal/googleapi"
)

// The SDK buffers one chunk before choosing multipart versus resumable. A
// bytes.Reader exactly at the chunk boundary has not returned EOF yet, so that
// boundary is resumable too. Exercise the command and actual upload requests.
func TestGmailImportRetryPolicyAtUploadBoundary(t *testing.T) {
	setTestConfigHome(t)

	for _, tc := range []struct {
		name       string
		delta      int
		setupFails bool
	}{
		{name: "below multipart fails closed", delta: -1, setupFails: true},
		{name: "exact setup fails closed", delta: 0, setupFails: true},
		{name: "above setup fails closed", delta: 1, setupFails: true},
		{name: "exact existing session recovers chunks", delta: 0},
		{name: "above existing session recovers chunks", delta: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			size := gapi.DefaultUploadChunkSize + tc.delta
			raw := []byte(testImportEML)
			raw = append(raw, bytes.Repeat([]byte("x"), size-len(raw))...)
			path := filepath.Join(t.TempDir(), "fixture.eml")
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			setupAttempts, multipartAttempts, chunkAttempts := 0, 0, 0
			var ranges []string
			firstChunkHash := sha256.Sum256(raw[:min(size, gapi.DefaultUploadChunkSize)])
			var sessionURL string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if r.Method != http.MethodPost {
					t.Errorf("unexpected method: %s", r.Method)
					http.Error(w, "unexpected method", http.StatusBadRequest)
					return
				}
				switch {
				case r.URL.Query().Get("uploadType") == "multipart":
					multipartAttempts++
					_, _ = io.Copy(io.Discard, r.Body)
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"error":{"code":503,"message":"ambiguous delivery"}}`)
				case r.URL.Query().Get("uploadType") == "resumable":
					setupAttempts++
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read setup: %v", err)
					}
					if strings.TrimSpace(string(body)) != "{}" || r.Header.Get("X-Upload-Content-Type") != "message/rfc822" {
						t.Errorf("setup must contain metadata only: bytes=%d, media type=%q", len(body), r.Header.Get("X-Upload-Content-Type"))
					}
					if tc.setupFails {
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = io.WriteString(w, `{"error":{"code":503,"message":"setup failed before media"}}`)
						return
					}
					w.Header().Set("Location", sessionURL)
					_, _ = io.WriteString(w, "{}")
				case r.URL.Path == "/upload-session":
					chunkAttempts++
					contentRange := r.Header.Get("Content-Range")
					ranges = append(ranges, contentRange)
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read chunk: %v", err)
					}
					if chunkAttempts <= 3 && (sha256.Sum256(body) != firstChunkHash || contentRange != ranges[0]) {
						t.Error("chunk recovery changed bytes or range within the existing session")
					}
					// Whole-request retries remain disabled. The SDK owns chunk
					// recovery within the already established resumable session.
					if chunkAttempts <= 2 {
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = io.WriteString(w, `{"error":{"code":503,"message":"interrupted chunk"}}`)
						return
					}
					if strings.HasSuffix(contentRange, "/*") {
						w.Header().Set("X-Http-Status-Code-Override", "308")
						w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", gapi.DefaultUploadChunkSize-1))
						_, _ = io.WriteString(w, "{}")
						return
					}
					if !bytes.Equal(body, raw[gapi.DefaultUploadChunkSize:]) {
						t.Error("final upload bytes changed")
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"id": "m-imported", "threadId": "t-imported"})
				default:
					t.Errorf("unexpected request path %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			sessionURL = server.URL + "/upload-session"
			transport := gogapi.NewRetryTransport(http.DefaultTransport)
			transport.BaseDelay = time.Millisecond
			svc := newGoogleTestServiceWithEndpoint(t, &http.Client{Transport: transport}, server.URL+"/", gmail.NewService)
			result := executeWithGmailTestService(t, []string{
				"--json", "--no-input", "--account", "fixture@example.test", "gmail", "import", path,
			}, svc)

			mu.Lock()
			defer mu.Unlock()
			if tc.delta < 0 {
				if result.err == nil || multipartAttempts != 1 || setupAttempts != 0 || chunkAttempts != 0 {
					t.Fatalf("multipart: error=%v, attempts=%d, setup=%d, chunks=%d", result.err, multipartAttempts, setupAttempts, chunkAttempts)
				}
				return
			}
			if tc.setupFails {
				if result.err == nil || setupAttempts != 1 || multipartAttempts != 0 || chunkAttempts != 0 {
					t.Fatalf("setup must fail closed: error=%v, setup=%d, multipart=%d, chunks=%d", result.err, setupAttempts, multipartAttempts, chunkAttempts)
				}
				return
			}
			if result.err != nil || setupAttempts != 1 || multipartAttempts != 0 || chunkAttempts != 4 {
				t.Fatalf("resumable: error=%v, setup=%d, multipart=%d, chunks=%d", result.err, setupAttempts, multipartAttempts, chunkAttempts)
			}
			if !strings.Contains(result.stdout, `"m-imported"`) {
				t.Fatalf("missing imported result: %s", result.stdout)
			}
			wantFinalRange := fmt.Sprintf("bytes %d-%d/%d", gapi.DefaultUploadChunkSize, size-1, size)
			if tc.delta == 0 {
				wantFinalRange = fmt.Sprintf("bytes */%d", size)
			}
			if ranges[len(ranges)-1] != wantFinalRange {
				t.Fatalf("final range=%q, want %q", ranges[len(ranges)-1], wantFinalRange)
			}
		})
	}
}
