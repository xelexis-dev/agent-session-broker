package clientstate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestProjectKnowledgeMergesConcurrentSourcesAndScopes(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	for _, source := range []string{strings.Repeat("a", 64), strings.Repeat("b", 64)} {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if _, err := s.SaveProjectKnowledge("a", map[string]ProjectChange{source: {Value: projectTestSupported}}, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	workers.Wait()
	got, err := s.LoadProjectKnowledge("a")
	if err != nil || len(got) != 2 {
		t.Fatal("concurrent source lost")
	}
	other, err := s.LoadProjectKnowledge("b")
	if err != nil || len(other) != 0 {
		t.Fatal("scope leaked")
	}
}

func TestProjectTerminalDiagnosticIsPersisted(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	event := DiagnosticEvent{At: time.Now(), SessionID: "11111111-1111-4111-8111-111111111111", Event: "reconnect-failed", Reason: "project-deleted", ErrorClass: "project-deleted"}
	if err := s.RecordDiagnostic(RegistrationKey("scope", "codex", event.SessionID), event); err != nil {
		t.Fatal(err)
	}
	diagnostic, err := s.LoadDiagnostics(RegistrationKey("scope", "codex", event.SessionID))
	if err != nil || diagnostic.Summary.LastFailureCode != "project-deleted" || diagnostic.Summary.LastFailureClass != "project-deleted" {
		t.Fatal("project terminal diagnostic lost")
	}
}

var projectTestSupported = ProjectKnowledge{GenerationID: "AAAAAAAAAAAAAAAAAAAAAAAAAA", Supported: true}

func openProjectTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func projectTestEntries(count int, value ProjectKnowledge) map[string]ProjectKnowledge {
	entries := make(map[string]ProjectKnowledge, count)
	for i := range count {
		entries[fmt.Sprintf("%064x", i)] = value
	}
	return entries
}

func seedProjectEntries(t *testing.T, s *Store, entries map[string]ProjectKnowledge) []byte {
	t.Helper()
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.projectFile("a"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return data
}

func legacy133Load(path string) (map[string]ProjectKnowledge, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]ProjectKnowledge{}, nil
	}
	if err != nil {
		return nil, errors.New("project knowledge is unreadable")
	}
	var out map[string]ProjectKnowledge
	if len(data) > 64<<10 || json.Unmarshal(data, &out) != nil || out == nil {
		return nil, errors.New("project knowledge is corrupt")
	}
	return out, nil
}

func legacy133Save(path string, entries map[string]ProjectKnowledge) error {
	release, err := lockFileWait(path+".lock", 5*time.Second)
	if err != nil {
		return errors.New("project knowledge is locked")
	}
	defer release()
	merged, err := legacy133Load(path)
	if err != nil {
		return err
	}
	for key, value := range entries {
		merged[key] = value
	}
	data, err := json.Marshal(merged)
	if err != nil || len(data) > 64<<10 {
		return errors.New("project knowledge is invalid")
	}
	return writeFile(path, data)
}

func TestProjectKnowledgeByteBoundariesAndFastPath(t *testing.T) {
	s := openProjectTestStore(t)
	path := s.projectFile("a")
	entries := projectTestEntries(500, projectTestSupported)
	data := seedProjectEntries(t, s, entries)
	if len(data) != 65501 {
		t.Fatalf("500 credential fixture has %d bytes", len(data))
	}
	for _, size := range []int{len(data), projectKnowledgeMax, projectKnowledgeMax + 1} {
		padded := append(bytes.Clone(data), bytes.Repeat([]byte(" "), size-len(data))...)
		if err := os.WriteFile(path, padded, 0600); err != nil {
			t.Fatal(err)
		}
		got, err := s.LoadProjectKnowledge("a")
		if size > projectKnowledgeMax {
			if err == nil || !strings.HasPrefix(err.Error(), "project-knowledge-oversized:") {
				t.Fatalf("oversized load = %v", err)
			}
			_, err = s.SaveProjectKnowledge("a", nil, nil)
			after, readErr := os.ReadFile(path)
			if !errors.Is(err, errProjectKnowledgeSave) || readErr != nil || !bytes.Equal(after, padded) {
				t.Fatal("failed load was overwritten")
			}
		} else if err != nil || len(got) != 500 {
			t.Fatalf("load at %d: %d entries, %v", size, len(got), err)
		}
	}

	seedProjectEntries(t, s, entries)
	added := CredentialSource("synthetic-new")
	changes := map[string]ProjectChange{added: {Value: projectTestSupported}}
	out, err := s.SaveProjectKnowledge("a", changes, func(key string) bool { return key == added })
	if err != nil || out.Bytes > projectKnowledgeCompactAt || out.Removed != 500 || !out.Keys[added] {
		t.Fatalf("501st credential save = %+v, %v", out, err)
	}

	// A padded on-disk file with an exact-threshold merged object takes the fast path.
	const stale = "unreferenced"
	exact := ProjectKnowledge{GenerationID: strings.Repeat("A", projectKnowledgeCompactAt-len(`{"unreferenced":{"generation_id":""}}`))}
	seedProjectEntries(t, s, map[string]ProjectKnowledge{stale: exact})
	out, err = s.SaveProjectKnowledge("a", nil, nil)
	if err != nil || out.Bytes != projectKnowledgeCompactAt || out.Removed != 0 || !out.Keys[stale] {
		t.Fatalf("fast path = %+v, %v", out, err)
	}
}

func TestProjectKnowledgeCompactionProtectsLiveStoredAndStopped(t *testing.T) {
	s := openProjectTestStore(t)
	entries := projectTestEntries(380, projectTestSupported)
	stopped := ProjectKnowledge{Terminal: "project_deleted"}
	entries["stopped-parent"], entries["stopped-child"], entries["registration:stopped"] = stopped, stopped, stopped
	entries["registration:clear"] = ProjectKnowledge{}
	entries["live"] = projectTestSupported
	token := "synthetic-stored"
	credential := CredentialSource(token)
	entries[credential] = projectTestSupported
	path := filepath.Join(s.sessionDir(strings.Repeat("b", 32)), "conn.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	// The credential is retained even when the session schema is unfamiliar.
	if err := os.WriteFile(path, []byte(`{"schema_version":100,"credential":{"access_token":"synthetic-stored"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	seedProjectEntries(t, s, entries)
	out, err := s.SaveProjectKnowledge("a", nil, func(key string) bool { return key == "live" })
	if err != nil || out.Removed != 381 || out.Entries != 5 {
		t.Fatalf("compaction = %+v, %v", out, err)
	}
	for _, key := range []string{"stopped-parent", "stopped-child", "registration:stopped", "live", credential} {
		if !out.Keys[key] {
			t.Fatal("compaction lost a protected entry")
		}
	}
	after, err := os.Stat(path)
	if err != nil || !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("credential scan touched conn.json")
	}
}

func TestProjectKnowledgeCompactionWithIncompleteCredentialScan(t *testing.T) {
	for _, scenario := range []string{"directory-permissions", "unreadable-connection", "corrupt-connection"} {
		t.Run(scenario, func(t *testing.T) {
			s := openProjectTestStore(t)
			parent := filepath.Join(s.Dir(), "sessions")
			path := filepath.Join(s.sessionDir(strings.Repeat("b", 32)), "conn.json")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			want := 1
			switch scenario {
			case "directory-permissions":
				if err := os.Chmod(parent, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(parent, 0700) })
				if _, err := os.ReadDir(parent); err == nil {
					// ACLs or privileges can ignore chmod; use the same scan error path.
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
			case "unreadable-connection":
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			case "corrupt-connection":
				want = 381
				if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			entries := projectTestEntries(380, projectTestSupported)
			entries["registration:clear"] = ProjectKnowledge{}
			seedProjectEntries(t, s, entries)
			out, err := s.SaveProjectKnowledge("a", nil, nil)
			if err != nil || out.Removed != want || out.Keys["registration:clear"] {
				t.Fatalf("compaction removed %d entries, want %d: %v", out.Removed, want, err)
			}
		})
	}
}

func TestProjectKnowledgePartialSavePrioritizesRegistrationStop(t *testing.T) {
	s := openProjectTestStore(t)
	stopped := projectTestSupported
	stopped.Terminal = "project_deleted"
	entries := projectTestEntries(409, stopped)
	data := seedProjectEntries(t, s, entries)
	registration := "registration:BBBBBBBBBBBBBBBBBBBBBBBBBB"
	newChild := CredentialSource("synthetic-new-child")
	regStop := ProjectKnowledge{Terminal: "project_deleted"}
	if len(data)+projectEntryBytes(registration, regStop)+1 > projectKnowledgeMax {
		t.Fatal("fixture has no space for the registration mark")
	}
	out, err := s.SaveProjectKnowledge("a", map[string]ProjectChange{
		newChild: {Value: projectTestSupported}, registration: {Value: regStop},
	}, nil)
	if !errors.Is(err, ErrProjectKnowledgeFull) || !out.Unsaved[newChild] || !out.Keys[registration] || out.Bytes > projectKnowledgeMax {
		t.Fatalf("partial save = %d bytes, saved registration %v, unsaved child %v: %v", out.Bytes, out.Keys[registration], out.Unsaved[newChild], err)
	}
	got, err := legacy133Load(s.projectFile("a"))
	if err != nil || len(got) != len(entries)+1 || got[registration] != regStop {
		t.Fatal("partial save lost an existing or new stop mark")
	}
}

func TestProjectKnowledgeStickyUntilExplicitClear(t *testing.T) {
	s := openProjectTestStore(t)
	value := projectTestSupported
	value.Terminal = "project_deleted"
	seedProjectEntries(t, s, map[string]ProjectKnowledge{"parent": value})
	for _, clear := range []bool{false, true} {
		if _, err := s.SaveProjectKnowledge("a", map[string]ProjectChange{"parent": {Value: projectTestSupported, Clear: clear}}, nil); err != nil {
			t.Fatal(err)
		}
		got, err := s.LoadProjectKnowledge("a")
		if clear {
			value.Terminal = ""
		}
		if err != nil || got["parent"] != value {
			t.Fatalf("stored parent after clear=%t: %v, %v", clear, got, err)
		}
	}
}

func TestProjectKnowledgeLegacyFormatRoundTrip(t *testing.T) {
	s := openProjectTestStore(t)
	path := s.projectFile("a")
	fixture := []byte(`{"parent":{"generation_id":"AAAAAAAAAAAAAAAAAAAAAAAAAA","supported":true},"registration:stopped":{"terminal":"project_deleted"}}`)
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadProjectKnowledge("a")
	if err != nil || got["parent"] != projectTestSupported || got["registration:stopped"].Terminal != "project_deleted" {
		t.Fatal("legacy fixture was not read")
	}
	if _, err := s.SaveProjectKnowledge("a", map[string]ProjectChange{"new": {Value: projectTestSupported}}, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	type legacyValue struct {
		GenerationID string `json:"generation_id,omitempty"`
		Supported    bool   `json:"supported,omitempty"`
		Terminal     string `json:"terminal,omitempty"`
	}
	var legacy map[string]legacyValue
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&legacy); err != nil || len(legacy) != 3 {
		t.Fatalf("unexpected file format: %v", err)
	}
	if err := legacy133Save(path, map[string]ProjectKnowledge{"legacy": projectTestSupported}); err != nil {
		t.Fatal(err)
	}
	got, err = s.LoadProjectKnowledge("a")
	if err != nil || len(got) != 4 || got["new"] != projectTestSupported || got["legacy"] != projectTestSupported {
		t.Fatal("legacy write could not be read")
	}
}

func TestProjectKnowledgeConcurrentProcesses(t *testing.T) {
	const childEnv = "ASB_TEST_PROJECT_KNOWLEDGE_CHILD"
	write := func(s *Store, prefix string) error {
		for i := range 300 {
			key := CredentialSource(fmt.Sprintf("%s-%d", prefix, i))
			out, err := s.SaveProjectKnowledge("a", map[string]ProjectChange{key: {Value: projectTestSupported}}, func(key string) bool {
				return key == CredentialSource(prefix+"-0")
			})
			if err != nil || out.Bytes > projectKnowledgeMax || !out.Keys[key] {
				return fmt.Errorf("concurrent write: %d bytes: %v", out.Bytes, err)
			}
		}
		return nil
	}
	if dir := os.Getenv(childEnv); dir != "" {
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := write(s, "child"); err != nil {
			t.Fatal(err)
		}
		return
	}
	s := openProjectTestStore(t)
	keep := map[string]ProjectKnowledge{"registration:stopped": {Terminal: "project_deleted"}}
	for _, prefix := range []string{"parent", "child"} {
		token := prefix + "-0"
		keep[CredentialSource(token)] = projectTestSupported
		if err := s.SaveSession(SessionKey("a", "codex", prefix, "synthetic-client"), SessionState{
			Registration: Registration{Secret: "synthetic-proof"},
			Credential:   &SessionCredential{AccessToken: token},
		}); err != nil {
			t.Fatal(err)
		}
	}
	seedProjectEntries(t, s, keep)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestProjectKnowledgeConcurrentProcesses$")
	cmd.Env = append(os.Environ(), childEnv+"="+s.Dir())
	done := make(chan error, 1)
	go func() { done <- cmd.Run() }()
	parentErr := write(s, "parent")
	childErr := <-done
	if parentErr != nil || childErr != nil {
		t.Fatalf("concurrent writes: parent %v, child %v", parentErr, childErr)
	}
	got, err := legacy133Load(s.projectFile("a"))
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range keep {
		if got[key] != value {
			t.Fatal("concurrent compaction lost a stored credential or stop mark")
		}
	}
}

func TestProjectKnowledgeLockTimeoutLeavesCommittedState(t *testing.T) {
	s := openProjectTestStore(t)
	path := s.projectFile("a")
	before := seedProjectEntries(t, s, map[string]ProjectKnowledge{"saved": projectTestSupported})
	other, err := Open(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	release, err := lockFile(other.projectFile("a") + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	unlocked := make(chan struct{})
	timer := time.AfterFunc(6*time.Second, func() {
		release()
		close(unlocked)
	})
	defer func() {
		if timer.Stop() {
			release()
		} else {
			<-unlocked
		}
	}()
	changes := map[string]ProjectChange{"new": {Value: projectTestSupported}}
	out, err := s.SaveProjectKnowledge("a", changes, nil)
	after, readErr := os.ReadFile(path)
	if !errors.Is(err, errProjectKnowledgeSave) || out.Keys != nil || readErr != nil || !bytes.Equal(after, before) {
		t.Fatal("timed-out write changed the committed state")
	}
	<-unlocked
	out, err = s.SaveProjectKnowledge("a", changes, nil)
	if err != nil || !out.Keys["new"] {
		t.Fatal("write did not recover after unlocking")
	}
}
