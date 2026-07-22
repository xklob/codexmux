package session

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const baselineTailBytes int64 = 4 << 20

var sessionIDPattern = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// DiscoverRollouts returns rollout JSONL files held open by the root process
// and its process descendants. Root descriptors retain numeric FD order so the
// root rollout precedes later subagent rollouts for current Codex versions.
func DiscoverRollouts(rootPID int) ([]string, error) {
	if rootPID <= 0 {
		return nil, fmt.Errorf("invalid process ID %d", rootPID)
	}
	pids := descendantPIDs(rootPID)
	seen := make(map[string]struct{})
	var paths []string
	for _, pid := range pids {
		processPaths, err := rolloutFDPaths(pid)
		if err != nil {
			if pid == rootPID && !os.IsNotExist(err) {
				return nil, err
			}
			continue
		}
		for _, path := range processPaths {
			if _, exists := seen[path]; exists {
				continue
			}
			seen[path] = struct{}{}
			paths = append(paths, path)
		}
	}
	return paths, nil
}

func SessionIDFromRollout(path string) string {
	return sessionIDPattern.FindString(filepath.Base(path))
}

// RootRollout identifies a parentless session_meta record. Child rollouts also
// carry the root session_id in 0.144.x, so filename/FD order alone is not a safe
// root discriminator.
func RootRollout(paths []string) (string, string) {
	metadata := rootRolloutMetadata(paths)
	return metadata.Path, metadata.ID
}

type rolloutMetadata struct {
	Path string
	ID   string
	CWD  string
}

func rootRolloutMetadata(paths []string) rolloutMetadata {
	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			continue
		}
		var meta struct {
			Type    string `json:"type"`
			Payload struct {
				ID             string `json:"id"`
				SessionID      string `json:"session_id"`
				ParentThreadID string `json:"parent_thread_id"`
				ThreadSource   string `json:"thread_source"`
				CWD            string `json:"cwd"`
			} `json:"payload"`
		}
		decodeErr := json.NewDecoder(file).Decode(&meta)
		_ = file.Close()
		if decodeErr != nil || meta.Type != "session_meta" || meta.Payload.ParentThreadID != "" || meta.Payload.ThreadSource == "subagent" {
			continue
		}
		id := meta.Payload.ID
		if id == "" {
			id = meta.Payload.SessionID
		}
		if id == "" {
			id = SessionIDFromRollout(path)
		}
		return rolloutMetadata{Path: path, ID: id, CWD: meta.Payload.CWD}
	}
	return rolloutMetadata{}
}

// FindResumeRollout finds an on-disk rollout whose filename contains the
// explicit UUID being resumed. Named sessions and picker-based resumes are
// discovered from open descriptors after Codex starts instead.
func FindResumeRollout(resumeID string) (string, error) {
	if !sessionIDPattern.MatchString(resumeID) {
		return "", nil
	}
	root := os.Getenv("CODEX_HOME")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve Codex home: %w", err)
		}
		root = filepath.Join(home, ".codex")
	}
	sessions := filepath.Join(root, "sessions")
	var match string
	var newest int64
	err := filepath.WalkDir(sessions, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "rollout-") || !strings.HasSuffix(entry.Name(), ".jsonl") || !strings.Contains(entry.Name(), resumeID) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if match == "" || info.ModTime().UnixNano() > newest {
			match = path
			newest = info.ModTime().UnixNano()
		}
		return nil
	})
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("find rollout for resumed session %s: %w", resumeID, err)
	}
	return match, nil
}

// ReadTokenBaseline extracts the latest total_token_usage object near the end
// of a rollout. Missing or incompatible records produce nil rather than guessed
// usage; the versioned monitor adapter can then surface an unavailable value.
func ReadTokenBaseline(path string) map[string]int64 {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil
	}
	start := info.Size() - baselineTailBytes
	if start < 0 {
		start = 0
	}
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return nil
	}
	reader := bufio.NewReader(file)
	if start > 0 {
		_, _ = reader.ReadString('\n')
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), int(baselineTailBytes))
	var latest map[string]int64
	for scanner.Scan() {
		var record struct {
			Type    string `json:"type"`
			Payload struct {
				Type string `json:"type"`
				Info struct {
					Total map[string]int64 `json:"total_token_usage"`
				} `json:"info"`
			} `json:"payload"`
		}
		if json.Unmarshal(scanner.Bytes(), &record) != nil || record.Type != "event_msg" || record.Payload.Type != "token_count" || len(record.Payload.Info.Total) == 0 {
			continue
		}
		latest = record.Payload.Info.Total
	}
	return latest
}

func zeroTokenBaseline() map[string]int64 {
	return map[string]int64{
		"input_tokens":            0,
		"cached_input_tokens":     0,
		"output_tokens":           0,
		"reasoning_output_tokens": 0,
		"total_tokens":            0,
	}
}

func descendantPIDs(root int) []int {
	result := []int{root}
	seen := map[int]struct{}{root: {}}
	for index := 0; index < len(result); index++ {
		pid := result[index]
		childrenPath := filepath.Join("/proc", strconv.Itoa(pid), "task", strconv.Itoa(pid), "children")
		contents, err := os.ReadFile(childrenPath)
		if err != nil {
			continue
		}
		var children []int
		for _, field := range strings.Fields(string(contents)) {
			child, err := strconv.Atoi(field)
			if err == nil {
				children = append(children, child)
			}
		}
		sort.Ints(children)
		for _, child := range children {
			if _, exists := seen[child]; exists {
				continue
			}
			seen[child] = struct{}{}
			result = append(result, child)
		}
	}
	return result
}

func rolloutFDPaths(pid int) ([]string, error) {
	directory := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool {
		left, leftErr := strconv.Atoi(entries[i].Name())
		right, rightErr := strconv.Atoi(entries[j].Name())
		if leftErr == nil && rightErr == nil {
			return left < right
		}
		return entries[i].Name() < entries[j].Name()
	})
	var paths []string
	for _, entry := range entries {
		path, err := os.Readlink(filepath.Join(directory, entry.Name()))
		if err != nil {
			continue
		}
		path = strings.TrimSuffix(path, " (deleted)")
		base := filepath.Base(path)
		if !filepath.IsAbs(path) || !strings.HasPrefix(base, "rollout-") || !strings.HasSuffix(base, ".jsonl") {
			continue
		}
		paths = append(paths, path)
	}
	return paths, nil
}
