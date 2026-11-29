package syncserver

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type HandoverSource struct {
	OK            bool   `json:"ok"`
	PredecessorID string `json:"predecessor_id"`
	TailscaleIP   string `json:"tailscale_ip"`
	SyncPort      int    `json:"sync_port"`
	SyncWorkspace string `json:"sync_workspace"`
	Reason        string `json:"reason"`
}

type PullResult struct {
	Status     string
	FilesCount int
	BytesRead  int64
	Err        error
}

func FetchHandoverSource(ctx context.Context, hubURL, mcpToken, predecessorID string) (HandoverSource, error) {
	u, err := url.Parse(strings.TrimSpace(hubURL))
	if err != nil {
		return HandoverSource{}, err
	}
	switch strings.ToLower(u.Scheme) {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/internal/handover/source"
	q := u.Query()
	q.Set("predecessor_id", strings.TrimSpace(predecessorID))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return HandoverSource{}, err
	}
	req.Header.Set("Authorization", "Bearer "+mcpToken)
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return HandoverSource{}, err
	}
	defer resp.Body.Close()

	var payload struct {
		Result HandoverSource `json:"result"`
		Error  string         `json:"error"`
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err := json.Unmarshal(body, &payload); err != nil {
		return HandoverSource{}, fmt.Errorf("handover source HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if resp.StatusCode != http.StatusOK {
		return payload.Result, fmt.Errorf("handover source HTTP %d: %s", resp.StatusCode, payload.Error)
	}
	return payload.Result, nil
}

func PullFromPredecessor(ctx context.Context, hubURLs, mcpToken, predecessorID, destRoot, mode string) PullResult {
	normMode, err := NormalizeMode(mode)
	if err != nil || normMode == ModeOff {
		return PullResult{Status: "off"}
	}
	if strings.TrimSpace(predecessorID) == "" {
		return PullResult{Status: "skipped_no_predecessor"}
	}
	var hubs []string
	for _, part := range strings.Split(hubURLs, ",") {
		if t := strings.TrimSpace(part); t != "" {
			hubs = append(hubs, t)
		}
	}
	if len(hubs) == 0 {
		return PullResult{Status: "failed:no_hub_url", Err: errors.New("no hub URL configured")}
	}

	syncCtx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()

	var src HandoverSource
	var lastErr error
	fetched := false
	for _, hubURL := range hubs {
		s, fetchErr := FetchHandoverSource(syncCtx, hubURL, mcpToken, predecessorID)
		if fetchErr == nil {
			src = s
			fetched = true
			if s.OK || s.Reason != "not_found" {
				break
			}
			continue
		}
		lastErr = fetchErr
	}
	if !fetched {
		return PullResult{Status: "failed:hub_source", Err: lastErr}
	}
	if !src.OK || src.TailscaleIP == "" || src.SyncPort <= 0 {
		reason := src.Reason
		if reason == "" {
			reason = "no_source"
		}
		return PullResult{Status: "skipped_" + reason}
	}

	parsedIP := net.ParseIP(strings.TrimSpace(src.TailscaleIP))
	if parsedIP == nil || parsedIP.To4() == nil || !isTailscaleIPv4(parsedIP.To4()) {
		return PullResult{Status: "failed:invalid_tailscale_ip", Err: fmt.Errorf("non-Tailscale sync IP rejected: %q", src.TailscaleIP)}
	}
	endpoint := fmt.Sprintf("http://%s/handover/workspace.tar.gz?mode=%s",
		net.JoinHostPort(parsedIP.To4().String(), fmt.Sprintf("%d", src.SyncPort)),
		url.QueryEscape(normMode),
	)
	token := DeriveToken(mcpToken, predecessorID)
	var files int
	var bytesRead int64
	var pullErr error
	for attempt := 0; attempt < 3; attempt++ {
		files, bytesRead, pullErr = PullArchive(syncCtx, endpoint, token, destRoot, DefaultMaxBytes)
		if pullErr == nil {
			return PullResult{Status: "ok", FilesCount: files, BytesRead: bytesRead}
		}
		if attempt < 2 {
			select {
			case <-syncCtx.Done():
				return PullResult{Status: "failed:transfer", Err: pullErr}
			case <-time.After(2 * time.Second):
			}
		}
	}
	return PullResult{Status: "failed:transfer", Err: pullErr}
}

func PullArchive(ctx context.Context, endpoint, bearerToken, destRoot string, maxBytes int64) (int, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+bearerToken)
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, 0, fmt.Errorf("sync server HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return extractTarGz(resp.Body, destRoot, maxBytes)
}

func extractTarGz(r io.Reader, destRoot string, maxBytes int64) (int, int64, error) {
	absRoot, err := filepath.Abs(destRoot)
	if err != nil {
		return 0, 0, err
	}
	if err := os.MkdirAll(absRoot, 0755); err != nil {
		return 0, 0, err
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		return 0, 0, err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var totalBytes int64
	var filesCount int

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return filesCount, totalBytes, err
		}
		cleanName := filepath.Clean(filepath.FromSlash(hdr.Name))
		if cleanName == "." || cleanName == ".." || cleanName == string(filepath.Separator) || filepath.IsAbs(cleanName) || strings.HasPrefix(cleanName, ".."+string(filepath.Separator)) {
			return filesCount, totalBytes, fmt.Errorf("unsafe archive path %q", hdr.Name)
		}
		targetPath := filepath.Join(absRoot, cleanName)
		rel, err := filepath.Rel(absRoot, targetPath)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filesCount, totalBytes, fmt.Errorf("archive path escapes root: %q", hdr.Name)
		}
		// Ensure no intermediate symlink in the target parent escapes absRoot (blocks chained symlink attacks)
		parentDir := filepath.Dir(targetPath)
		if evalRoot, errRoot := filepath.EvalSymlinks(absRoot); errRoot == nil {
			if evalParent, errParent := filepath.EvalSymlinks(parentDir); errParent == nil {
				if relEval, errRel := filepath.Rel(evalRoot, evalParent); errRel != nil || relEval == ".." || strings.HasPrefix(relEval, ".."+string(filepath.Separator)) {
					return filesCount, totalBytes, fmt.Errorf("parent symlink escapes root: %q", hdr.Name)
				}
			}
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, 0755); err != nil {
				return filesCount, totalBytes, err
			}
		case tar.TypeReg, tar.TypeRegA:
			if maxBytes > 0 && totalBytes+hdr.Size > maxBytes {
				return filesCount, totalBytes, fmt.Errorf("extracted workspace exceeds limit (%d bytes)", maxBytes)
			}
			if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
				return filesCount, totalBytes, err
			}
			mode := os.FileMode(hdr.Mode) & 0777
			if mode == 0 {
				mode = 0644
			}
			f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil && os.IsPermission(err) {
				_ = os.Chmod(targetPath, 0644)
				_ = os.Remove(targetPath)
				f, err = os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			}
			if err != nil {
				return filesCount, totalBytes, err
			}
			n, copyErr := io.Copy(f, io.LimitReader(tr, hdr.Size))
			closeErr := f.Close()
			if copyErr != nil {
				return filesCount, totalBytes, copyErr
			}
			if closeErr != nil {
				return filesCount, totalBytes, closeErr
			}
			totalBytes += n
			filesCount++
		case tar.TypeSymlink:
			linkDest := hdr.Linkname
			if filepath.IsAbs(linkDest) {
				return filesCount, totalBytes, fmt.Errorf("absolute symlink not allowed: %q -> %q", hdr.Name, linkDest)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(targetPath), linkDest))
			relLink, err := filepath.Rel(absRoot, resolved)
			if err != nil || relLink == ".." || strings.HasPrefix(relLink, ".."+string(filepath.Separator)) {
				return filesCount, totalBytes, fmt.Errorf("symlink escapes root: %q -> %q", hdr.Name, linkDest)
			}
			if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
				return filesCount, totalBytes, err
			}
			_ = os.Remove(targetPath)
			if err := os.Symlink(linkDest, targetPath); err != nil {
				return filesCount, totalBytes, err
			}
			filesCount++
		}
	}
	return filesCount, totalBytes, nil
}
