package syncserver

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	ModeOff    = "off"
	ModeSource = "source"
	ModeFull   = "full"

	DefaultMaxBytes = 500 * 1024 * 1024 // 500 MiB
	DefaultTimeout  = 90 * time.Second
)

var sourceExcludedDirs = map[string]bool{
	"node_modules": true,
	".next":        true,
	".nuxt":        true,
	"dist":         true,
	"build":        true,
	"target":       true,
	".cache":       true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
}

func NormalizeMode(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" || v == "false" || v == "0" || v == ModeOff {
		return ModeOff, nil
	}
	if v == "true" || v == "1" || v == "auto" || v == ModeSource {
		return ModeSource, nil
	}
	if v == ModeFull {
		return ModeFull, nil
	}
	return "", fmt.Errorf("sync-workspace must be off, source, or full (got %q)", raw)
}

func DeriveToken(mcpToken, runnerID string) string {
	mac := hmac.New(sha256.New, []byte(mcpToken))
	mac.Write([]byte("workspace-sync:" + strings.TrimSpace(runnerID)))
	return hex.EncodeToString(mac.Sum(nil))
}

func DetectTailscaleIPv4(ctx context.Context) (string, error) {
	// 1. Try tailscale CLI first if available
	if bin, err := exec.LookPath("tailscale"); err == nil {
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(c, bin, "ip", "-4").Output()
		if err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				ip := net.ParseIP(strings.TrimSpace(line))
				if ip != nil && ip.To4() != nil && isTailscaleIPv4(ip.To4()) {
					return ip.To4().String(), nil
				}
			}
		}
	}
	// 2. Fallback: scan local network interfaces for CGNAT 100.64.0.0/10
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP == nil {
				continue
			}
			if ip4 := ipNet.IP.To4(); ip4 != nil && isTailscaleIPv4(ip4) {
				return ip4.String(), nil
			}
		}
	}
	return "", errors.New("no active Tailscale IPv4 address found")
}

func isTailscaleIPv4(ip net.IP) bool {
	// Tailscale CGNAT range: 100.64.0.0/10 (100.64.0.0 - 100.127.255.255)
	return len(ip) == 4 && ip[0] == 100 && ip[1] >= 64 && ip[1] <= 127
}

type Server struct {
	root     string
	token    string
	maxBytes int64
	ip       string
	port     int
	httpSrv  *http.Server
	ln       net.Listener
}

func Start(bindIP, root, mcpToken, runnerID string) (*Server, error) {
	if strings.TrimSpace(bindIP) == "" {
		return nil, errors.New("bindIP is required")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(bindIP, "0"))
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", bindIP, err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return nil, errors.New("unexpected listener address type")
	}
	s := &Server{
		root:     absRoot,
		token:    DeriveToken(mcpToken, runnerID),
		maxBytes: DefaultMaxBytes,
		ip:       bindIP,
		port:     tcpAddr.Port,
		ln:       ln,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/handover/workspace.tar.gz", s.handleExport)
	s.httpSrv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = s.httpSrv.Serve(ln)
	}()
	return s, nil
}

func (s *Server) IP() string { return s.ip }
func (s *Server) Port() int  { return s.port }

func (s *Server) Close(ctx context.Context) error {
	if s == nil || s.httpSrv == nil {
		return nil
	}
	return s.httpSrv.Shutdown(ctx)
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(auth, "Bearer ") {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	bearer := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	if s.token == "" || subtle.ConstantTimeCompare([]byte(bearer), []byte(s.token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	mode, err := NormalizeMode(r.URL.Query().Get("mode"))
	if err != nil || mode == ModeOff {
		mode = ModeSource
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("X-Workspace-Sync-Mode", mode)
	w.WriteHeader(http.StatusOK)
	if err := writeWorkspaceTarGz(r.Context(), w, s.root, mode, s.maxBytes); err != nil {
		// Abort the HTTP response stream without writing a valid gzip/tar trailer
		// so the receiver never treats a truncated archive as complete.
		panic(http.ErrAbortHandler)
	}
}

func writeWorkspaceTarGz(ctx context.Context, dst io.Writer, root, mode string, maxBytes int64) error {
	gz := gzip.NewWriter(dst)
	tw := tar.NewWriter(gz)

	var written int64
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil // skip unreadable transient files
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." {
			return nil
		}
		name := filepath.Base(path)
		if mode == ModeSource {
			if d.IsDir() && sourceExcludedDirs[name] {
				return filepath.SkipDir
			}
			if !d.IsDir() && strings.HasSuffix(strings.ToLower(name), ".log") {
				return nil
			}
		}
		info, err := os.Lstat(path)
		if err != nil {
			return nil
		}
		var linkTarget string
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil || filepath.IsAbs(target) {
				return nil // skip unreadable or absolute symlinks
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(path), target))
			relTarget, relErr := filepath.Rel(root, resolved)
			if relErr != nil || relTarget == ".." || strings.HasPrefix(relTarget, ".."+string(filepath.Separator)) {
				return nil // skip symlinks escaping workspace root
			}
			linkTarget = target
		}
		hdr, err := tar.FileInfoHeader(info, linkTarget)
		if err != nil {
			return nil
		}
		hdr.Name = filepath.ToSlash(rel)
		if info.IsDir() && !strings.HasSuffix(hdr.Name, "/") {
			hdr.Name += "/"
		}
		if !info.Mode().IsRegular() {
			return tw.WriteHeader(hdr)
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			return nil
		}
		size := fi.Size()
		if maxBytes > 0 && written+size > maxBytes {
			return fmt.Errorf("workspace exceeds max sync size (%d bytes)", maxBytes)
		}
		written += size
		hdr.Size = size
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, io.LimitReader(f, size))
		return copyErr
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}
