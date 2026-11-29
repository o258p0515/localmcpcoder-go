package syncserver

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"os"
	"path/filepath"
	"testing"
)

func TestNormalizeModeDefaultsOff(t *testing.T) {
	for _, raw := range []string{"", "off", "false", "0"} {
		got, err := NormalizeMode(raw)
		if err != nil || got != ModeOff {
			t.Fatalf("NormalizeMode(%q) = (%q, %v), want off", raw, got, err)
		}
	}
	for _, raw := range []string{"source", "true", "auto"} {
		got, err := NormalizeMode(raw)
		if err != nil || got != ModeSource {
			t.Fatalf("NormalizeMode(%q) = (%q, %v), want source", raw, got, err)
		}
	}
	if got, err := NormalizeMode("full"); err != nil || got != ModeFull {
		t.Fatalf("NormalizeMode(full) = (%q, %v)", got, err)
	}
	if _, err := NormalizeMode("invalid"); err == nil {
		t.Fatal("expected error for invalid mode")
	}
}

func TestServerAndPullSourceVsFullAndAuth(t *testing.T) {
	srcDir := t.TempDir()
	mustWrite := func(rel, content string) {
		p := filepath.Join(srcDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("repo/main.go", "package main\n")
	mustWrite("repo/.git/HEAD", "ref: refs/heads/feat/test\n")
	mustWrite("repo/node_modules/pkg/index.js", "module.exports = 1;\n")
	mustWrite("repo/debug.log", "noisy log\n")

	const mcpToken = "super-secret-mcp-token-123456"
	const runnerID = "gh-linux-101"
	srv, err := Start("127.0.0.1", srcDir, mcpToken, runnerID)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Close(context.Background())

	baseURL := fmt.Sprintf("http://127.0.0.1:%d/handover/workspace.tar.gz", srv.Port())

	// Unauthorized request must fail with 401
	resp, err := http.Get(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	// Pull in source mode: keeps main.go & .git/HEAD, skips node_modules & .log
	dstSource := t.TempDir()
	token := DeriveToken(mcpToken, runnerID)
	files, _, err := PullArchive(context.Background(), baseURL+"?mode=source", token, dstSource, DefaultMaxBytes)
	if err != nil {
		t.Fatalf("PullArchive source failed: %v", err)
	}
	if files != 2 {
		t.Fatalf("expected 2 files in source mode, got %d", files)
	}
	if _, err := os.Stat(filepath.Join(dstSource, "repo/main.go")); err != nil {
		t.Fatal("missing repo/main.go")
	}
	if _, err := os.Stat(filepath.Join(dstSource, "repo/.git/HEAD")); err != nil {
		t.Fatal("missing repo/.git/HEAD")
	}
	if _, err := os.Stat(filepath.Join(dstSource, "repo/node_modules/pkg/index.js")); !os.IsNotExist(err) {
		t.Fatal("node_modules should be excluded in source mode")
	}

	// Pull in full mode: keeps node_modules & debug.log too
	dstFull := t.TempDir()
	filesFull, _, err := PullArchive(context.Background(), baseURL+"?mode=full", token, dstFull, DefaultMaxBytes)
	if err != nil {
		t.Fatalf("PullArchive full failed: %v", err)
	}
	if filesFull != 4 {
		t.Fatalf("expected 4 files in full mode, got %d", filesFull)
	}
}

func TestExtractBlocksPathTraversal(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	data := []byte("evil")
	_ = tw.WriteHeader(&tar.Header{Name: "../../etc/evil.txt", Mode: 0644, Size: int64(len(data))})
	_, _ = tw.Write(data)
	_ = tw.Close()
	_ = gz.Close()

	_, _, err := extractTarGz(&buf, t.TempDir(), DefaultMaxBytes)
	if err == nil {
		t.Fatal("expected error for path traversal entry")
	}
}

func TestTruncatedExportAbortsAndFailsClient(t *testing.T) {
	srcDir := t.TempDir()
	// Create a file larger than a tiny maxBytes limit
	if err := os.WriteFile(filepath.Join(srcDir, "big.bin"), bytes.Repeat([]byte("A"), 4096), 0644); err != nil {
		t.Fatal(err)
	}
	srv, err := Start("127.0.0.1", srcDir, "tok-123", "runner-1")
	if err != nil {
		t.Fatal(err)
	}
	srv.maxBytes = 1024
	defer srv.Close(context.Background())

	url := fmt.Sprintf("http://127.0.0.1:%d/handover/workspace.tar.gz?mode=full", srv.Port())
	_, _, err = PullArchive(context.Background(), url, DeriveToken("tok-123", "runner-1"), t.TempDir(), DefaultMaxBytes)
	if err == nil {
		t.Fatal("expected error when server aborts truncated tar.gz stream, got nil")
	}
}

func TestPullFromPredecessorNormalizesWssAndFallsBack(t *testing.T) {
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/handover/source" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":{"ok":false,"predecessor_id":"p1","reason":"sync_off"}}`))
	}))
	defer hubSrv.Close()

	wsURL := strings.Replace(hubSrv.URL, "http://", "ws://", 1)
	res := PullFromPredecessor(context.Background(), "http://127.0.0.1:1,"+wsURL, "tok", "p1", t.TempDir(), "source")
	if res.Status != "skipped_sync_off" {
		t.Fatalf("expected skipped_sync_off after fallback + ws->http normalization, got status=%q err=%v", res.Status, res.Err)
	}
}

func TestExtractOverwritesReadOnlyGitObject(t *testing.T) {
	dst := t.TempDir()
	roPath := filepath.Join(dst, ".git", "objects", "ab", "123456")
	if err := os.MkdirAll(filepath.Dir(roPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(roPath, []byte("old-readonly"), 0444); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	payload := []byte("new-object-bytes")
	if err := tw.WriteHeader(&tar.Header{Name: ".git/objects/ab/123456", Mode: 0444, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()

	files, _, err := extractTarGz(&buf, dst, DefaultMaxBytes)
	if err != nil {
		t.Fatalf("extractTarGz failed overwriting read-only file: %v", err)
	}
	if files != 1 {
		t.Fatalf("expected 1 file extracted, got %d", files)
	}
	got, err := os.ReadFile(roPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new-object-bytes" {
		t.Fatalf("got %q, want %q", string(got), "new-object-bytes")
	}
}
