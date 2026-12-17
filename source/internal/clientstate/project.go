package clientstate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	projectKnowledgeMax       = 64 << 10
	projectKnowledgeCompactAt = 48 << 10
)

var (
	ErrProjectKnowledgeFull = errors.New("project-knowledge-full")
	errProjectKnowledgeSave = errors.New("project-knowledge-save-failed")
)

func CredentialSource(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Provenance is a credential fingerprint, never a bearer or diagnostic field.
type ProjectKnowledge struct {
	GenerationID string `json:"generation_id,omitempty"`
	Supported    bool   `json:"supported,omitempty"`
	Terminal     string `json:"terminal,omitempty"`
}

type ProjectChange struct {
	Value ProjectKnowledge
	Clear bool // explicit recovery may remove a stored stop mark
}

type ProjectSaveResult struct {
	Entries, Bytes, Removed int
	Keys                    map[string]bool
	Unsaved                 map[string]bool
}

func (s *Store) projectFile(scope string) string {
	sum := sha256.Sum256([]byte(scope))
	return filepath.Join(s.dir, "project-"+hex.EncodeToString(sum[:16])+".json")
}
func (s *Store) LoadProjectKnowledge(scope string) (map[string]ProjectKnowledge, error) {
	data, err := os.ReadFile(s.projectFile(scope))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]ProjectKnowledge{}, nil
	}
	if err != nil {
		return nil, errors.New("project-knowledge-unreadable: project knowledge is unreadable")
	}
	var out map[string]ProjectKnowledge
	if len(data) > projectKnowledgeMax {
		return nil, errors.New("project-knowledge-oversized: Local project knowledge exceeds 65,536 bytes and was not loaded. Requests stay stopped to keep project stop marks; ask the operator to check the client state (see xbroker_docs topic=errors).")
	}
	if json.Unmarshal(data, &out) != nil || out == nil {
		return nil, errors.New("project-knowledge-corrupt: project knowledge is corrupt")
	}
	return out, nil
}
func (s *Store) SaveProjectKnowledge(scope string, changes map[string]ProjectChange, live func(string) bool) (ProjectSaveResult, error) {
	path := s.projectFile(scope)
	release, err := lockFileWait(path+".lock", 5*time.Second)
	if err != nil {
		return ProjectSaveResult{}, errProjectKnowledgeSave
	}
	original, err := s.LoadProjectKnowledge(scope)
	if err != nil {
		release()
		return ProjectSaveResult{}, errProjectKnowledgeSave
	}
	merged := mergeProjectChanges(original, changes)
	data, _ := json.Marshal(merged)
	if len(data) <= projectKnowledgeCompactAt {
		defer release()
		return writeProjectKnowledge(path, merged, data, 0, nil)
	}
	release()

	sources := s.storedCredentialSources()
	release, err = lockFileWait(path+".lock", 5*time.Second)
	if err != nil {
		return ProjectSaveResult{}, errProjectKnowledgeSave
	}
	defer release()
	current, err := s.LoadProjectKnowledge(scope)
	if err != nil {
		return ProjectSaveResult{}, errProjectKnowledgeSave
	}
	merged = mergeProjectChanges(current, changes)
	keep := func(key string) bool {
		if sources == nil || sources[key] || (live != nil && live(key)) {
			return true
		}
		if _, changed := changes[key]; changed {
			return true
		}
		// Another writer can publish a new credential after the scan passes it.
		before, existed := original[key]
		after, exists := current[key]
		return exists && (!existed || before != after)
	}
	removed := compactProjectKnowledge(merged, keep)
	data, _ = json.Marshal(merged)
	if len(data) <= projectKnowledgeMax {
		return writeProjectKnowledge(path, merged, data, removed, nil)
	}

	partial := mergeProjectChanges(current, nil)
	removed = compactProjectKnowledge(partial, keep)
	unsaved, clears := fitProjectChanges(partial, merged, changes)
	data, _ = json.Marshal(partial)
	return writeProjectKnowledge(path, partial, data, removed+clears, unsaved)
}

func mergeProjectChanges(entries map[string]ProjectKnowledge, changes map[string]ProjectChange) map[string]ProjectKnowledge {
	merged := make(map[string]ProjectKnowledge, len(entries))
	for key, value := range entries {
		merged[key] = value
	}
	for key, change := range changes {
		value := change.Value
		if value.Terminal == "" && !change.Clear {
			value.Terminal = entries[key].Terminal
		}
		merged[key] = value
	}
	return merged
}

func compactProjectKnowledge(entries map[string]ProjectKnowledge, keep func(string) bool) int {
	before := len(entries)
	for key, value := range entries {
		if value.Terminal == "" && (strings.HasPrefix(key, "registration:") || !keep(key)) {
			delete(entries, key)
		}
	}
	return before - len(entries)
}

func fitProjectChanges(entries, merged map[string]ProjectKnowledge, changes map[string]ProjectChange) (map[string]bool, int) {
	var priority [4][]string
	for key, change := range changes {
		switch {
		case merged[key].Terminal != "" && strings.HasPrefix(key, "registration:"):
			priority[0] = append(priority[0], key)
		case merged[key].Terminal != "":
			priority[1] = append(priority[1], key)
		case change.Clear:
			priority[2] = append(priority[2], key)
		default:
			priority[3] = append(priority[3], key)
		}
	}
	data, _ := json.Marshal(entries)
	size := len(data)
	unsaved := make(map[string]bool)
	removed := 0
	for _, keys := range priority {
		sort.Strings(keys)
		for _, key := range keys {
			old, existed := entries[key]
			value, kept := merged[key]
			nextSize := size
			if existed {
				nextSize -= projectEntryBytes(key, old)
			}
			if kept {
				nextSize += projectEntryBytes(key, value)
				if !existed && len(entries) > 0 {
					nextSize++
				}
			} else if existed && len(entries) > 1 {
				nextSize--
			}
			if nextSize > projectKnowledgeMax {
				unsaved[key] = true
				continue
			}
			size = nextSize
			if kept {
				entries[key] = value
			} else if existed {
				delete(entries, key)
				removed++
			}
		}
	}
	return unsaved, removed
}

// The braces of the single-entry object are already counted in the total.
func projectEntryBytes(key string, value ProjectKnowledge) int {
	data, _ := json.Marshal(map[string]ProjectKnowledge{key: value})
	return len(data) - 2
}

func writeProjectKnowledge(path string, entries map[string]ProjectKnowledge, data []byte, removed int, unsaved map[string]bool) (ProjectSaveResult, error) {
	if len(data) > projectKnowledgeMax || writeFile(path, data) != nil {
		return ProjectSaveResult{}, errProjectKnowledgeSave
	}
	keys := make(map[string]bool, len(entries))
	for key := range entries {
		keys[key] = true
	}
	result := ProjectSaveResult{Entries: len(entries), Bytes: len(data), Removed: removed, Keys: keys, Unsaved: unsaved}
	if len(unsaved) != 0 {
		return result, ErrProjectKnowledgeFull
	}
	return result, nil
}

// A nil result means the scan was incomplete and cannot justify removing keys.
func (s *Store) storedCredentialSources() map[string]bool {
	sources := make(map[string]bool)
	parent := filepath.Join(s.dir, "sessions")
	if _, ok := plainPath(parent, true); !ok {
		if _, err := os.Lstat(parent); errors.Is(err, fs.ErrNotExist) {
			return sources
		}
		return nil
	}
	dirs, err := os.ReadDir(parent)
	if err != nil {
		return nil
	}
	for _, dir := range dirs {
		if !dir.IsDir() || !diagnosticKey.MatchString(dir.Name()) {
			continue
		}
		session := s.sessionDir(dir.Name())
		if _, ok := plainPath(session, true); !ok {
			return nil
		}
		path := filepath.Join(session, "conn.json")
		if _, ok := plainPath(path, false); !ok {
			if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil
		}
		var state struct {
			Credential struct {
				AccessToken string `json:"access_token"`
			} `json:"credential"`
		}
		if json.Unmarshal(data, &state) == nil && state.Credential.AccessToken != "" {
			sources[CredentialSource(state.Credential.AccessToken)] = true
		}
	}
	return sources
}
