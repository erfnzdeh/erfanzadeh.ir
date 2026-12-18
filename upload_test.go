package main

import (
	"bytes"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestServer(t *testing.T) *server {
	t.Helper()
	dir := t.TempDir()
	s := &server{
		assetsDir:  filepath.Join(dir, "assets"),
		uploadsDir: filepath.Join(dir, "uploads"),
		countsFile: filepath.Join(dir, "downloads.json"),
		ipsFile:    filepath.Join(dir, "ips.json"),
		counts:     map[string]int{},
		ips:        map[string]string{},
	}
	for _, d := range []string{s.assetsDir, s.uploadsDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// multipartHead returns the opening of a multipart body for one "file" part,
// so a test can stream the file contents itself and stall or abort mid-way.
func multipartHead(t *testing.T, filename string) (head []byte, tail []byte, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if _, err := mw.CreateFormFile("file", filename); err != nil {
		t.Fatal(err)
	}
	head = append([]byte(nil), buf.Bytes()...)
	buf.Reset()
	mw.Close()
	return head, buf.Bytes(), mw.FormDataContentType()
}

func uploadRequest(t *testing.T, filename, body string) *http.Request {
	t.Helper()
	head, tail, contentType := multipartHead(t, filename)
	payload := append(append(head, body...), tail...)
	req := httptest.NewRequest(http.MethodPost, "/upload", bytes.NewReader(payload))
	req.Header.Set("Content-Type", contentType)
	req.RemoteAddr = "192.0.2.7:4321"
	return req
}

func tempLeftovers(t *testing.T, s *server) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(s.uploadsDir, tempUploadPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return left
}

func TestUploadStoresFileAndIP(t *testing.T) {
	s := newTestServer(t)

	rec := httptest.NewRecorder()
	s.handleUpload(rec, uploadRequest(t, "../../notes.txt", "hello"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %q", rec.Code, rec.Body.String())
	}

	got, err := os.ReadFile(filepath.Join(s.uploadsDir, "notes.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("stored file = %q, %v; want %q", got, err, "hello")
	}
	if s.ips["notes.txt"] != "192.0.2.7" {
		t.Fatalf("ip = %q, want 192.0.2.7", s.ips["notes.txt"])
	}
	if left := tempLeftovers(t, s); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

func TestUploadRejectsDotDot(t *testing.T) {
	s := newTestServer(t)
	rec := httptest.NewRecorder()
	s.handleUpload(rec, uploadRequest(t, "..", "x"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestAbortedUploadKeepsExistingFile(t *testing.T) {
	s := newTestServer(t)
	existing := filepath.Join(s.uploadsDir, "a.txt")
	if err := os.WriteFile(existing, []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}

	head, _, contentType := multipartHead(t, "a.txt")
	pr, pw := io.Pipe()
	go func() {
		pw.Write(head)
		pw.Write([]byte("partial new conte"))
		pw.CloseWithError(errors.New("client went away"))
	}()
	req := httptest.NewRequest(http.MethodPost, "/upload", pr)
	req.Header.Set("Content-Type", contentType)

	rec := httptest.NewRecorder()
	s.handleUpload(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatalf("aborted upload reported success")
	}

	got, err := os.ReadFile(existing)
	if err != nil || string(got) != "old" {
		t.Fatalf("existing upload = %q, %v; want it untouched", got, err)
	}
	if left := tempLeftovers(t, s); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

// A slow upload must not hold s.mu while its body is still arriving, or every
// listing and download counter waits for it.
func TestSlowUploadDoesNotBlockListOrDownload(t *testing.T) {
	s := newTestServer(t)
	if err := os.WriteFile(filepath.Join(s.assetsDir, "keep.bin"), []byte("asset"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.uploadsDir, "big.bin"), []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}

	head, tail, contentType := multipartHead(t, "big.bin")
	pr, pw := io.Pipe()
	req := httptest.NewRequest(http.MethodPost, "/upload", pr)
	req.Header.Set("Content-Type", contentType)

	uploadDone := make(chan int)
	go func() {
		rec := httptest.NewRecorder()
		s.handleUpload(rec, req)
		uploadDone <- rec.Code
	}()

	pw.Write(head)
	pw.Write([]byte("first half, "))

	within := func(label string, fn func()) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			fn()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s blocked behind an in-flight upload", label)
		}
	}

	within("list", func() {
		rec := httptest.NewRecorder()
		s.handleList(rec, httptest.NewRequest(http.MethodGet, "/files/", nil))
		if rec.Code != http.StatusOK {
			t.Errorf("list status = %d", rec.Code)
		}
		if strings.Contains(rec.Body.String(), tempUploadPrefix) {
			t.Errorf("listing exposes in-flight temp file: %s", rec.Body.String())
		}
	})
	within("download", func() {
		rec := httptest.NewRecorder()
		s.handleDownload(rec, httptest.NewRequest(http.MethodGet, "/files/big.bin", nil))
		if rec.Body.String() != "old" {
			t.Errorf("download during upload = %q, want the complete old file", rec.Body.String())
		}
	})

	pw.Write([]byte("second half"))
	pw.Write(tail)
	pw.Close()

	if code := <-uploadDone; code != http.StatusOK {
		t.Fatalf("upload status = %d", code)
	}
	got, _ := os.ReadFile(filepath.Join(s.uploadsDir, "big.bin"))
	if string(got) != "first half, second half" {
		t.Fatalf("stored file = %q", got)
	}
}

func TestRemoveStaleTempUploads(t *testing.T) {
	s := newTestServer(t)
	stale := filepath.Join(s.uploadsDir, tempUploadPrefix+"123")
	kept := filepath.Join(s.uploadsDir, "real.txt")
	for _, p := range []string{stale, kept} {
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	removeStaleTempUploads(s.uploadsDir)

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale temp upload still present: %v", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("real upload removed: %v", err)
	}
}
