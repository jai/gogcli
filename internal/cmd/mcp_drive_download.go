package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

const (
	mcpArtifactMaxBytes = 20 * 1024 * 1024
	mcpArtifactTTL      = 15 * time.Minute
	mcpArtifactRetry    = 5 * time.Second
	mcpArtifactSlots    = 5
)

type mcpArtifactStore struct {
	mu        sync.Mutex
	dirs      map[string]*time.Timer
	closed    bool
	removeAll func(string) error
}

func (s *mcpArtifactStore) reserve() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", fmt.Errorf("MCP artifact store is closed")
	}
	if len(s.dirs) >= mcpArtifactSlots {
		return "", fmt.Errorf("MCP artifact capacity reached (5 files); wait for expiry")
	}
	tempRoot, err := filepath.Abs(os.TempDir())
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(tempRoot, "gog-mcp-artifact-")
	if err != nil {
		return "", err
	}
	if s.dirs == nil {
		s.dirs = make(map[string]*time.Timer)
	}
	s.dirs[dir] = nil
	return dir, nil
}

func (s *mcpArtifactStore) removeDirectory(dir string) error {
	if s.removeAll != nil {
		return s.removeAll(dir)
	}
	return os.RemoveAll(dir)
}

func (s *mcpArtifactStore) remove(dir string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeLocked(dir)
}

func (s *mcpArtifactStore) removeLocked(dir string) {
	timer, ok := s.dirs[dir]
	if !ok {
		return
	}
	if timer != nil {
		timer.Stop()
	}
	if err := s.removeDirectory(dir); err != nil {
		// An expired or failed download still uses its slot until it is gone.
		s.scheduleRemovalLocked(dir, mcpArtifactRetry)
		return
	}
	delete(s.dirs, dir)
}

func (s *mcpArtifactStore) scheduleRemovalLocked(dir string, delay time.Duration) {
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.dirs[dir] == timer {
			s.removeLocked(dir)
		}
	})
	s.dirs[dir] = timer
}

func (s *mcpArtifactStore) expire(dir string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if timer, ok := s.dirs[dir]; s.closed || !ok || timer != nil {
		return time.Time{}, false
	}
	expires := time.Now().Add(mcpArtifactTTL)
	s.scheduleRemovalLocked(dir, mcpArtifactTTL)
	return expires, true
}

func (s *mcpArtifactStore) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	// Try every remaining directory immediately. Retry failures for as long
	// as the process lives, without holding up shutdown on a locked file.
	for dir := range s.dirs {
		s.removeLocked(dir)
	}
}

func mcpDriveDownloadTool() mcpToolSpec {
	return mcpToolSpec{
		Name: "drive_download", Service: "drive", Risk: mcpRiskRead,
		Description: "Download a Drive file or export a Google document to a server-owned local artifact. Up to 20 MiB, 5 retained files per server, expires after 15 minutes or server shutdown. Removal is retried if blocked by the OS while the server process lives. Local clients must copy the artifact before expiry. Requires explicit drive_download selection. Unavailable on Windows.",
		Options: []mcp.ToolOption{
			mcp.WithIdempotentHintAnnotation(false),
			mcp.WithString("file_id", mcp.Required(), mcp.Description("Drive file ID")),
			mcp.WithString("format", mcp.Description("Optional Google-native export: pdf|csv|xlsx|pptx|txt|png|docx|md|html")),
			mcp.WithInteger("max_bytes", mcp.DefaultNumber(mcpArtifactMaxBytes), mcp.Min(1), mcp.Max(mcpArtifactMaxBytes)),
		},
		BuildArgs: func(req mcp.CallToolRequest) ([]string, error) {
			id, err := requireMCPString(req, "file_id")
			if err != nil {
				return nil, err
			}
			maxBytes := req.GetInt("max_bytes", mcpArtifactMaxBytes)
			if maxBytes < 1 || maxBytes > mcpArtifactMaxBytes {
				return nil, fmt.Errorf("max_bytes must be between 1 and %d", mcpArtifactMaxBytes)
			}
			args := []string{"drive", "download", "--max-bytes", strconv.Itoa(maxBytes)}
			format := strings.TrimSpace(req.GetString("format", ""))
			if err := validateDriveDownloadFormatFlag(format); err != nil {
				return nil, err
			}
			if format != "" {
				args = append(args, "--format", format)
			}
			return append(args, "--", id), nil
		},
	}
}

func mcpRunDownloadTool(ctx context.Context, opts mcpRunOptions) *mcp.CallToolResult {
	// Unix modes do not guarantee private Windows artifacts, and a protected
	// child ACL alone cannot prevent replacement through a shared temp parent.
	if runtime.GOOS == "windows" {
		return mcp.NewToolResultError("MCP Drive downloads are unavailable on Windows: private artifact storage is not supported")
	}
	store := opts.artifacts
	dir, err := store.reserve()
	if err != nil {
		return mcp.NewToolResultError(err.Error())
	}
	success := false
	defer func() {
		if !success {
			store.remove(dir)
		}
	}()
	args := append([]string(nil), opts.commandArgs...)
	separator := -1
	for i, arg := range args {
		if arg == "--" {
			separator = i
			break
		}
	}
	if separator < 0 {
		return mcp.NewToolResultError("invalid download arguments")
	}
	args = append(args[:separator], append([]string{"--out", filepath.Join(dir, "download")}, args[separator:]...)...)
	opts.commandArgs = args
	opts.artifacts = nil
	result := mcpRunGogTool(ctx, opts)
	if result.IsError {
		return result
	}
	for _, arg := range opts.baseArgs {
		if arg == "--dry-run" {
			return result
		}
	}
	encoded, err := json.Marshal(result.StructuredContent)
	if err != nil {
		return mcp.NewToolResultError("invalid download receipt")
	}
	var payload struct {
		Stdout struct {
			Path string `json:"path"`
			Size int64  `json:"size"`
		} `json:"stdout"`
	}
	if err = json.Unmarshal(encoded, &payload); err != nil {
		return mcp.NewToolResultError("invalid download receipt")
	}
	path := payload.Stdout.Path
	if filepath.Dir(path) != dir {
		return mcp.NewToolResultError("download returned a path outside its artifact directory")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > mcpArtifactMaxBytes || info.Size() != payload.Stdout.Size {
		return mcp.NewToolResultError("invalid downloaded artifact")
	}
	file, err := os.Open(path) //nolint:gosec // regular file verified inside the server-owned private artifact directory
	if err != nil {
		return mcp.NewToolResultError("cannot read downloaded artifact")
	}
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	closeErr := file.Close()
	if err != nil || closeErr != nil {
		return mcp.NewToolResultError("cannot hash downloaded artifact")
	}
	expires, available := store.expire(dir)
	if !available {
		return mcp.NewToolResultError("artifact store closed before download completed")
	}
	success = true
	return mcp.NewToolResultStructuredOnly(mcpCommandResult{Tool: opts.tool.Name, Service: opts.tool.Service, Risk: string(opts.tool.Risk), Stdout: map[string]any{
		"artifact_id": filepath.Base(dir), "path": path, "size": info.Size(), "sha256": hex.EncodeToString(hash.Sum(nil)), "expires_at": expires.UTC().Format(time.RFC3339),
	}})
}
