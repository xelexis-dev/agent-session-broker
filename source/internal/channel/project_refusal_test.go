package channel

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/xelexis-dev/agent-session-broker/source/internal/access"
	"github.com/xelexis-dev/agent-session-broker/source/internal/clientstate"
	"github.com/xelexis-dev/agent-session-broker/source/internal/controlpanel"
	"github.com/xelexis-dev/agent-session-broker/source/internal/protocol"
)

func TestProjectRefusalTrustProvenanceAndReset(t *testing.T) {
	state, err := clientstate.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := newProjectTracker(state, "scope-a")
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Repeat("A", 26)
	source := credentialSource("synthetic-credential")
	parent := credentialSource("synthetic-admission")
	if terminalProjectError(p.refusal(source, 410, []byte(`{"error":"project_deleted"}`))) {
		t.Fatal("untrusted refusal taught support")
	}
	p.initialized(source, parent, &mcp.InitializeResult{Capabilities: &mcp.ServerCapabilities{Experimental: map[string]any{protocol.ProjectRefusalCapability: map[string]any{"projectGenerationId": old}}}})
	for _, tc := range []struct {
		status int
		body   string
	}{{410, ""}, {410, "<html>proxy</html>"}, {404, `{"error":"unknown"}`}, {403, `{"error":"project_deleted"}`}} {
		if p.refusal(source, tc.status, []byte(tc.body)) != nil {
			t.Fatal("proxy or unknown response became terminal")
		}
	}
	if p.hint(parent) != old {
		t.Fatal("admission provenance not associated")
	}
	if p.hint(credentialSource("replacement-admission")) != "" {
		t.Fatal("superseded source hint leaked")
	}
	if !terminalProjectError(p.refusal(source, 410, []byte(`{"error":"project_deleted"}`))) {
		t.Fatal("known deleted generation did not stop")
	}
	reloaded, err := newProjectTracker(state, "scope-a")
	if err != nil || !terminalProjectError(reloaded.terminal(source)) {
		t.Fatal("terminal did not survive restart")
	}
	p.reset(source)
	if p.hint(source) != "" || p.terminal(source) != nil {
		t.Fatal("explicit recovery retained old hint or terminal")
	}
	p.initialized(source, parent, &mcp.InitializeResult{Capabilities: &mcp.ServerCapabilities{}})
	if p.hint(source) != "" || terminalProjectError(p.refusal(source, 410, []byte(`{"error":"project_deleted"}`))) {
		t.Fatal("authenticated unsupported negotiation retained knowledge")
	}
	other, _ := newProjectTracker(state, "scope-b")
	if other.hint(source) != "" {
		t.Fatal("scope leak")
	}
}

func TestProjectRefusalDirectDeviceAndPollStopWithoutRetry(t *testing.T) {
	for _, operation := range []string{"direct", "device", "poll"} {
		t.Run(operation, func(t *testing.T) {
			var calls atomic.Int32
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(protocol.ProjectGenerationHeader) != strings.Repeat("A", 26) {
					t.Error("missing learned hint")
				}
				calls.Add(1)
				w.WriteHeader(410)
				w.Write([]byte(`{"error":"project_deleted"}`))
			}))
			defer s.Close()
			c := newInstantDeviceAuthClient(s.URL+"/mcp?project=p", "synthetic-admission", s.Client())
			c.projectState, _ = newProjectTracker(nil, "scope")
			c.projectState.learn(c.projectSource, "", strings.Repeat("A", 26), true)
			invoke := func() error {
				switch operation {
				case "direct":
					_, err := c.exchange(t.Context(), directCodeRequest{Recovery: true})
					return err
				case "device":
					_, err := c.requestCode(t.Context(), deviceCodeRequest{})
					return err
				default:
					_, _, err := pollDeviceToken(t.Context(), c, "synthetic-code", time.Second, time.Now().Add(time.Hour), realPollClock())
					return err
				}
			}
			if err := invoke(); !terminalProjectError(err) {
				t.Fatalf("lost project terminal: %v", err)
			}
			if err := invoke(); !terminalProjectError(err) || calls.Load() != 1 {
				t.Fatal("terminal retried")
			}
		})
	}
}

func TestProjectUnavailableRemainsRetryableAndCancellationWorks(t *testing.T) {
	p, _ := newProjectTracker(nil, "scope")
	p.learn("source", "", strings.Repeat("A", 26), true)
	for _, code := range []string{"project_disabled", "project_deleting"} {
		err := p.refusal("source", 403, []byte(`{"error":"`+code+`"}`))
		var temporary *directTransientError
		if terminalProjectError(err) || !errors.As(err, &temporary) || temporary.retryAfter != 30*time.Second {
			t.Fatal("unavailability became terminal or unbounded retry")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if realPollClock().sleep(ctx, 30*time.Second) != context.Canceled {
		t.Fatal("retry not cancelable")
	}
}

type projectRefusalBackend struct{}

func (projectRefusalBackend) Sessions(context.Context, string) ([]controlpanel.Session, error) {
	return nil, nil
}
func (projectRefusalBackend) Detach(context.Context, string, string) error { return nil }
func (projectRefusalBackend) DeleteProject(context.Context, string) error  { return nil }

func TestProjectDeletedBeforeNextInitializeStopsAndDisabledRecovers(t *testing.T) {
	store, err := controlpanel.OpenSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if store.Setup("synthetic-project-password") != nil || store.CreateProject("brk") != nil {
		t.Fatal("setup")
	}
	token, err := store.IssueToken("brk", "synthetic-session")
	if err != nil {
		t.Fatal(err)
	}
	central := recoveryBroker(t)
	server := httptest.NewTLSServer(controlpanel.New(store, projectRefusalBackend{}, central.Config.Handler))
	defer server.Close()
	state, _ := clientstate.Open(t.TempDir())
	tracker, _ := newProjectTracker(state, "scope")
	makeUp := func() *brokerUpstream {
		up := newTestBrokerUpstream(t.Context(), server.URL+"/mcp?project=brk")
		up.projectState = tracker
		up.transport = server.Client().Transport
		up.setBearerToken(token)
		t.Cleanup(func() { up.Close() })
		return up
	}
	first := makeUp()
	if _, err := first.session(t.Context()); err != nil {
		t.Fatal(err)
	}
	generation := tracker.hint(credentialSource(token))
	if generation == "" {
		t.Fatal("authenticated initialize did not teach generation")
	}
	var info access.TokenInfo
	if err := call(t.Context(), first, access.TokenInfoTool, struct{}{}, &info); err != nil || info.ProjectGenerationID != generation || !info.ProjectRefusals {
		t.Fatal("authenticated token-info lost generation")
	}
	first.Close()
	if store.SaveProject("brk", "token", false, "") != nil {
		t.Fatal("disable")
	}
	second := makeUp()
	var attempts atomic.Int32
	_, err = initialBrokerTools(t.Context(), second, func(int) time.Duration {
		attempts.Add(1)
		if store.SaveProject("brk", "token", true, "") != nil {
			t.Error("reenable")
		}
		return time.Millisecond
	})
	if err != nil || attempts.Load() != 1 {
		t.Fatalf("disabled did not recover: %v", err)
	}
	second.Close()
	// Delete and recreate through the real panel API; no token tombstone survives.
	jar, _ := cookiejar.New(nil)
	browser := *server.Client()
	browser.Jar = jar
	browser.CheckRedirect = noRedirect
	csrfPattern := regexp.MustCompile(`name="csrf" value="([^"]+)"`)
	csrf := ""
	request := func(path string, form url.Values) {
		t.Helper()
		var response *http.Response
		var err error
		if form == nil {
			response, err = browser.Get(server.URL + path)
		} else {
			form.Set("csrf", csrf)
			response, err = browser.PostForm(server.URL+path, form)
		}
		if err != nil {
			t.Fatal("panel request failed")
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		if response.StatusCode != 200 && response.StatusCode != 303 {
			t.Fatalf("panel request status %d", response.StatusCode)
		}
		if match := csrfPattern.FindSubmatch(body); len(match) == 2 {
			csrf = string(match[1])
		}
	}
	request("/login", nil)
	request("/login", url.Values{"username": {"admin"}, "password": {"synthetic-project-password"}})
	request("/", nil)
	request("/projects/delete", url.Values{"project": {"brk"}, "confirmName": {"brk"}})
	if store.CreateProject("brk") != nil {
		t.Fatal("recreate")
	}
	third := makeUp()
	_, err = initialBrokerTools(t.Context(), third, func(int) time.Duration { t.Fatal("deleted project kept retrying"); return 0 })
	if !terminalProjectError(err) {
		t.Fatalf("deleted project did not stop: %v", err)
	}
	if tracker.generation(credentialSource(token)) != generation {
		t.Fatal("refusal overwrote trusted generation")
	}
}

func TestProjectTerminalResumePreservesSavedRegistration(t *testing.T) {
	tracker, _ := newProjectTracker(nil, "scope")
	source := credentialSource("synthetic-credential")
	tracker.learn(source, "", strings.Repeat("A", 26), true)
	tracker.refusal(source, 404, []byte(`{"error":"project_not_found"}`))
	up := newTestBrokerUpstream(t.Context(), "https://unused.example/mcp?project=p")
	defer up.Close()
	up.setBearerToken("synthetic-credential")
	up.projectState = tracker
	binding := &ingressBinding{mu: &sync.Mutex{}, identity: protocol.AttachRequest{Harness: "codex", SessionID: "11111111-1111-4111-8111-111111111111", PID: 123, CWD: "/synthetic"}, durable: &durableRegistration{registrationID: strings.Repeat("A", 26), secret: "synthetic-proof", revision: 7, clientID: "synthetic-client"}}
	opts := (durableOptions{backoff: func(int) time.Duration { t.Fatal("terminal resumed again"); return 0 }}).withDefaults()
	if _, ok := resumeDurable(t.Context(), up, binding, opts, ""); ok {
		t.Fatal("deleted resume succeeded")
	}
	if binding.durable.registrationID != strings.Repeat("A", 26) || binding.durable.secret != "synthetic-proof" || binding.durable.revision != 7 {
		t.Fatal("deleted project discarded saved proof")
	}
	if binding.resumeStopReason != "project-deleted" || !strings.Contains(binding.receiveReason, "preserved") {
		t.Fatal("terminal diagnostic missing")
	}
}

func TestProjectRecoveryFirstRequestDoesNotReuseSupersededHint(t *testing.T) {
	var hint atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hint.Store(r.Header.Get(protocol.ProjectGenerationHeader))
		writeDirectGrant(w, []string{"session:register"})
	}))
	defer server.Close()
	c := newInstantDeviceAuthClient(server.URL+"/mcp?project=p", "synthetic-new-admission", server.Client())
	c.projectState, _ = newProjectTracker(nil, "scope")
	oldCredential := "synthetic-old-credential"
	oldSource := credentialSource(oldCredential)
	c.projectState.learn(oldSource, "", strings.Repeat("A", 26), true)
	c.projectState.refusal(oldSource, 410, []byte(`{"error":"project_deleted"}`))
	auth := &sessionAuth{state: clientstate.SessionState{AdmissionFingerprint: credentialSource("synthetic-old-admission"), Credential: &clientstate.SessionCredential{AccessToken: oldCredential}, Registration: clientstate.Registration{RegistrationID: strings.Repeat("B", 26), Secret: "synthetic-proof", Revision: 9}}}
	opts := durableOptions{device: &deviceAuthOptions{authorizer: c}}
	opts.resetSupersededProjectSource(auth)
	if auth.state.Credential != nil || auth.state.Registration.Secret != "synthetic-proof" || auth.state.Registration.Revision != 9 || auth.state.Registration.RegistrationID != strings.Repeat("B", 26) {
		t.Fatal("token change did not reset terminal while preserving registration")
	}
	if c.projectState.hint(oldSource) != "" {
		t.Fatal("superseded credential hint still active")
	}
	if _, err := c.exchange(t.Context(), directCodeRequest{}); err != nil {
		t.Fatal(err)
	}
	if hint.Load() != "" {
		t.Fatal("first recovery request reused superseded hint")
	}
}

func TestProjectExplicitRecoveryCannotCreateRegistrationInNewGeneration(t *testing.T) {
	central := recoveryBroker(t)
	tracker, _ := newProjectTracker(nil, "scope")
	up := newTestBrokerUpstream(t.Context(), central.URL+"/mcp?project=brk")
	defer up.Close()
	up.projectState = tracker
	oldID := strings.Repeat("A", 26)
	tracker.entries["registration:"+oldID] = clientstate.ProjectKnowledge{GenerationID: strings.Repeat("B", 26), Terminal: "project_deleted"}
	state, _ := clientstate.Open(t.TempDir())
	id := protocol.AttachRequest{Harness: "codex", SessionID: "11111111-1111-4111-8111-111111111111", PID: 123, CWD: "/synthetic", ChannelID: "lease", Name: "worker"}
	binding := &ingressBinding{mu: &sync.Mutex{}, identity: id, durable: &durableRegistration{registrationID: oldID, secret: strings.Repeat("s", 40), revision: 7, clientID: "synthetic-client", key: "synthetic-key"}}
	opts := durableOptions{state: state, backoff: func(int) time.Duration { t.Fatal("not-found retried"); return 0 }}
	if _, err := registerProjectSafe(t.Context(), up, binding, opts, id); !terminalProjectError(err) {
		t.Fatalf("recovery did not refuse: %v", err)
	}
	if binding.durable.registrationID != oldID || binding.durable.revision != 7 {
		t.Fatal("explicit recovery replaced saved registration")
	}
	var sessions []protocol.Session
	if err := call(t.Context(), up, "list_sessions", struct{}{}, &sessions); err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 0 {
		t.Fatal("explicit recovery created a fresh registration")
	}
}

func TestProjectLateAuthenticatedResponseCannotRestartStoppedSource(t *testing.T) {
	p, _ := newProjectTracker(nil, "scope")
	p.learn("credential", "admission", strings.Repeat("A", 26), true)
	p.refusal("credential", 410, []byte(`{"error":"project_deleted"}`))
	// This reply was authenticated before deletion, but completed after the refusal.
	p.learn("credential", "admission", strings.Repeat("A", 26), true)
	if !terminalProjectError(p.terminal("credential")) {
		t.Fatal("late authenticated response erased project terminal")
	}
}

func TestProjectChildProvenanceAndExplicitRecoveryFenceLateLearning(t *testing.T) {
	p, _ := newProjectTracker(nil, "scope")
	p.learn("old-child", "admission", strings.Repeat("A", 26), true)
	sourceRevision, parentRevision := p.versions("old-child", "admission")
	p.reset("old-child")
	p.reset("admission")
	p.learn("old-child", "admission", strings.Repeat("A", 26), true, sourceRevision, parentRevision)
	if p.hint("old-child") != "" || p.hint("admission") != "" {
		t.Fatal("late learning reactivated superseded hint")
	}
	p.inherit("replacement-child", "admission")
	if p.hint("replacement-child") != "" {
		t.Fatal("new child inherited superseded hint")
	}
	p.learn("current-child", "admission", strings.Repeat("B", 26), true)
	p.inherit("next-child", "admission")
	if p.hint("next-child") != strings.Repeat("B", 26) {
		t.Fatal("current provenance lost")
	}
	p.refusal("current-child", 410, []byte(`{"error":"project_deleted"}`))
	p.inherit("late-issued-child", "admission")
	if !terminalProjectError(p.terminal("late-issued-child")) {
		t.Fatal("late issued child bypassed project terminal")
	}
}

const (
	projectTestScope        = "synthetic-scope"
	projectTestGeneration   = "AAAAAAAAAAAAAAAAAAAAAAAAAA"
	projectTestRegistration = "registration:BBBBBBBBBBBBBBBBBBBBBBBBBB"
	projectTestStopped      = "synthetic-stopped-source"
)

func projectTestFile(store *clientstate.Store) string {
	sum := sha256.Sum256([]byte(projectTestScope))
	return filepath.Join(store.Dir(), fmt.Sprintf("project-%x.json", sum[:16]))
}

func seedProjectTestFile(t *testing.T, store *clientstate.Store, entries map[string]clientstate.ProjectKnowledge) {
	t.Helper()
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectTestFile(store), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func nearCapProject(t *testing.T) (*clientstate.Store, map[string]clientstate.ProjectKnowledge, string) {
	t.Helper()
	store, err := clientstate.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent := credentialSource("synthetic-admission")
	supported := clientstate.ProjectKnowledge{GenerationID: projectTestGeneration, Supported: true}
	stopped := supported
	stopped.Terminal = "project_deleted"
	entries := map[string]clientstate.ProjectKnowledge{
		parent: supported, projectTestStopped: stopped, projectTestRegistration: stopped,
	}
	for i := range 497 {
		entries[fmt.Sprintf("%064x", i)] = supported
	}
	seedProjectTestFile(t, store, entries)
	info, err := os.Stat(projectTestFile(store))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 64<<10 || info.Size()+131 <= 64<<10 {
		t.Fatalf("fixture must be within one credential of the cap: %d bytes", info.Size())
	}
	return store, entries, parent
}

func TestProjectKnowledgeAtCapStillAcceptsNewCredential(t *testing.T) {
	store, entries, parent := nearCapProject(t)
	tracker, err := newProjectTracker(store, projectTestScope)
	if err != nil {
		t.Fatal(err)
	}
	const token = "synthetic-new-session-credential"
	child, second := credentialSource(token), credentialSource("synthetic-another-credential")
	tracker.inherit(child, parent)
	tracker.learn(second, parent, projectTestGeneration, true)
	for _, source := range []string{child, parent} {
		if err := tracker.terminal(source); err != nil {
			t.Fatalf("new credential blocked after saving at capacity: %v", err)
		}
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "project-test", Version: "1.3.3"}, nil)
	server.AddTool(&mcp.Tool{Name: "list_sessions", InputSchema: map[string]any{"type": "object"}},
		func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "[]"}}}, nil
		})
	remote := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	defer remote.Close()
	up := newTestBrokerUpstream(t.Context(), remote.URL)
	defer up.Close()
	up.projectState = tracker
	up.setBearerToken(token)
	var sessions []protocol.Session
	if err := call(t.Context(), up, "list_sessions", struct{}{}, &sessions); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(projectTestFile(store))
	var persisted map[string]clientstate.ProjectKnowledge
	if err != nil || len(data) > 64<<10 || json.Unmarshal(data, &persisted) != nil || persisted == nil {
		t.Fatal("saved file is unreadable by the 1.3.3 loader")
	}
	for _, key := range []string{projectTestStopped, projectTestRegistration} {
		if persisted[key] != entries[key] {
			t.Fatal("compaction lost a stop mark")
		}
	}
	for _, key := range []string{child, second} {
		if _, found := persisted[key]; !found {
			t.Fatal("compaction lost a new credential")
		}
	}
}

func openProjectTestTracker(t *testing.T, store *clientstate.Store) *projectTracker {
	t.Helper()
	p, err := newProjectTracker(store, projectTestScope)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func deviceProjectTestConnection(t *testing.T, tracker *projectTracker, parent, token, registration string) (*ingressServer, *ingressBinding, *brokerUpstream) {
	t.Helper()
	up := newTestBrokerUpstream(t.Context(), "https://unused.example/mcp?project=synthetic")
	t.Cleanup(func() { _ = up.Close() })
	up.projectState = tracker
	up.setBearerToken(token)
	authorizer := &deviceAuthClient{projectState: tracker, projectSource: parent, projectToken: "synthetic-admission"}
	opts := (durableOptions{device: &deviceAuthOptions{authorizer: authorizer, newUpstream: func(string) Upstream { return up }}}).withDefaults()
	b := &ingressBinding{mu: &sync.Mutex{}, durable: &durableRegistration{
		registrationID: registration, session: &sessionAuth{state: clientstate.SessionState{
			AdmissionFingerprint: parent,
			Credential:           &clientstate.SessionCredential{AccessToken: token},
		}},
	}}
	srv := &ingressServer{opts: opts}
	return srv, b, up
}

func TestProjectKnowledgeAtCapDeviceCredentialAndHandover(t *testing.T) {
	for _, scenario := range []string{"new-device-credential", "handover"} {
		t.Run(scenario, func(t *testing.T) {
			store, _, parent := nearCapProject(t)
			tracker := openProjectTestTracker(t, store)
			const token = "synthetic-device-credential"
			registration := ""
			if scenario == "handover" {
				registration = "CCCCCCCCCCCCCCCCCCCCCCCCCC"
			}
			srv, b, up := deviceProjectTestConnection(t, tracker, parent, token, registration)
			if projectUpstream(srv.ensureUpstream(b)) != up {
				t.Fatal("device upstream unavailable")
			}
			if tracker.hint(up.projectSource) != projectTestGeneration || tracker.terminal(up.projectSource) != nil {
				t.Fatal("device credential lost inherited generation or was blocked")
			}
			if err := srv.opts.projectTerminal(b); err != nil {
				t.Fatal(err)
			}
			got, err := store.LoadProjectKnowledge(projectTestScope)
			if err != nil || got[up.projectSource].GenerationID != projectTestGeneration {
				t.Fatal("device generation was not saved")
			}
		})
	}
}

func TestProjectKnowledgeCompactionPreservesResetCredentialGeneration(t *testing.T) {
	store, entries, parent := nearCapProject(t)
	const token = "synthetic-reset-device"
	child := credentialSource(token)
	delete(entries, fmt.Sprintf("%064x", 0))
	entries[child] = clientstate.ProjectKnowledge{GenerationID: projectTestGeneration, Supported: true}
	seedProjectTestFile(t, store, entries)
	key := clientstate.SessionKey(projectTestScope, "codex", "synthetic-session", "synthetic-client")
	if err := store.SaveSession(key, clientstate.SessionState{
		Registration: clientstate.Registration{Secret: "synthetic-proof"},
		Credential:   &clientstate.SessionCredential{AccessToken: token},
	}); err != nil {
		t.Fatal(err)
	}
	// Reset before compaction so only a fresh tracker's disk scan can protect the child.
	tracker := openProjectTestTracker(t, store)
	tracker.reset(child)
	reset, err := store.LoadProjectKnowledge(projectTestScope)
	if err != nil || reset[child].Supported || reset[child].GenerationID != projectTestGeneration {
		t.Fatal("reset lost the saved generation")
	}
	for i := range 380 {
		reset[fmt.Sprintf("%064x", i)] = clientstate.ProjectKnowledge{GenerationID: projectTestGeneration, Supported: true}
	}
	seedProjectTestFile(t, store, reset)
	compactor := openProjectTestTracker(t, store)
	compactor.inherit(credentialSource("synthetic-trigger"), parent)
	restarted := openProjectTestTracker(t, store)
	srv, b, up := deviceProjectTestConnection(t, restarted, parent, token, "CCCCCCCCCCCCCCCCCCCCCCCCCC")
	srv.ensureUpstream(b)
	if up.expectedProjectGeneration != projectTestGeneration || restarted.hint(child) != "" {
		t.Fatal("restart lost the reset credential's expected generation")
	}
}

func TestProjectKnowledgeConcurrentTrackers(t *testing.T) {
	first, _, parent := nearCapProject(t)
	second, err := clientstate.Open(first.Dir())
	if err != nil {
		t.Fatal(err)
	}
	a, b := openProjectTestTracker(t, first), openProjectTestTracker(t, second)
	var workers sync.WaitGroup
	for i, tracker := range []*projectTracker{a, b} {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for j := range 300 {
				source := credentialSource(fmt.Sprintf("synthetic-%d-%d", i, j))
				tracker.learn(source, parent, projectTestGeneration, true)
				if tracker.terminal(source) != nil || tracker.hint(source) != projectTestGeneration {
					t.Error("concurrent save blocked or lost a live child")
					return
				}
				data, err := os.ReadFile(projectTestFile(first))
				if err != nil || len(data) > 64<<10 {
					t.Error("concurrent write exceeded the file cap")
					return
				}
			}
			for j := range 300 {
				if tracker.hint(credentialSource(fmt.Sprintf("synthetic-%d-%d", i, j))) != projectTestGeneration {
					t.Error("compaction lost this tracker's live child")
					return
				}
			}
		}()
	}
	workers.Wait()
	restarted := openProjectTestTracker(t, first)
	if !terminalProjectError(restarted.terminal(projectTestStopped)) || restarted.entries[projectTestRegistration].Terminal == "" {
		t.Fatal("concurrent compaction lost a stop mark")
	}
}

func TestProjectKnowledgeOnlyDirtyKeysCanReturnAfterCompaction(t *testing.T) {
	store, old, parent := nearCapProject(t)
	a, b := openProjectTestTracker(t, store), openProjectTestTracker(t, store)
	a.inherit(credentialSource("synthetic-a"), parent)
	b.inherit(credentialSource("synthetic-b"), parent)
	stale := fmt.Sprintf("%064x", 0)
	persisted, err := store.LoadProjectKnowledge(projectTestScope)
	if err != nil || persisted[stale].Supported || b.entries[stale].Supported {
		t.Fatal("a stale entry returned to disk or stayed in the idle cache")
	}
	// The old writer still merges its entire map and can restore compacted keys.
	for _, key := range []string{stale, fmt.Sprintf("%064x", 1)} {
		persisted[key] = old[key]
	}
	for i := 2; i < 380; i++ {
		key := fmt.Sprintf("%064x", i)
		persisted[key] = old[key]
	}
	seedProjectTestFile(t, store, persisted)
	a.learn(credentialSource("synthetic-next"), parent, projectTestGeneration, true)
	after, err := store.LoadProjectKnowledge(projectTestScope)
	if err != nil || after[stale].Supported {
		t.Fatal("old writer's revived entry stayed after compaction")
	}
}

func TestProjectKnowledgeSaveFailureKeepsDirtyForRetry(t *testing.T) {
	store, _, parent := nearCapProject(t)
	tracker := openProjectTestTracker(t, store)
	path := projectTestFile(store) + ".lock"
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	source := credentialSource("synthetic-dirty")
	tracker.learn(source, parent, projectTestGeneration, true)
	up := newTestBrokerUpstream(t.Context(), "https://unused.example/mcp")
	defer up.Close()
	up.projectState = tracker
	if tracker.terminal(source) != nil || tracker.saveCode != projectSaveFailed {
		t.Fatal("local write failure blocked credential or omitted the diagnostic")
	}
	if msg := authVersions(t.Context(), up, authStatus{}).Message; !strings.HasPrefix(msg, projectSaveFailed+":") {
		t.Fatalf("auth_status message = %q", msg)
	}
	restarted := openProjectTestTracker(t, store)
	if restarted.stateError != nil || !terminalProjectError(restarted.terminal(projectTestStopped)) || restarted.entries[projectTestRegistration].Terminal == "" {
		t.Fatal("failed write affected restart or lost a stop mark")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	tracker.learn(credentialSource("synthetic-next"), parent, projectTestGeneration, true)
	got, err := store.LoadProjectKnowledge(projectTestScope)
	if err != nil || tracker.saveCode != "" || len(tracker.dirty) != 0 || got[source].GenerationID != projectTestGeneration {
		t.Fatal("next save did not retry the dirty credential and recover")
	}
}

func TestProjectKnowledgeFullKeepsLocalStopsAndReportsSafeDiagnostics(t *testing.T) {
	store, err := clientstate.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stopped := clientstate.ProjectKnowledge{GenerationID: strings.Repeat("C", 26), Supported: true, Terminal: "project_deleted"}
	entries := map[string]clientstate.ProjectKnowledge{strings.Repeat("b", 34): stopped}
	for i := range 408 {
		entries[fmt.Sprintf("%064x", i)] = stopped
	}
	seedProjectTestFile(t, store, entries)
	log, err := os.Create(filepath.Join(t.TempDir(), "diagnostics"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	stderr := os.Stderr
	os.Stderr = log
	defer func() { os.Stderr = stderr }()

	tracker := openProjectTestTracker(t, store)
	bearer := "synthetic-asb_s_secret"
	source := credentialSource(bearer)
	srv, b, up := deviceProjectTestConnection(t, tracker, "synthetic-parent", bearer, "BBBBBBBBBBBBBBBBBBBBBBBBBB")
	tracker.learn(source, "", projectTestGeneration, true)
	if tracker.saveCode != projectSaveFull || tracker.terminal(source) != nil {
		t.Fatal("full protected file blocked a new credential or omitted the diagnostic")
	}
	wrapped := srv.ensureUpstream(b)
	out := authVersions(t.Context(), wrapped, authStatus{Status: authAuthorized})
	if !strings.HasPrefix(out.Message, projectSaveFull+":") {
		t.Fatalf("auth_status message = %q", out.Message)
	}
	if message := authVersions(t.Context(), wrapped, authStatus{Message: "existing diagnostic"}).Message; message != "existing diagnostic" {
		t.Fatal("save warning replaced an existing diagnostic")
	}
	if err := tracker.refusal(source, http.StatusGone, []byte(`{"error":"project_deleted"}`)); !terminalProjectError(err) || !terminalProjectError(tracker.terminal(source)) {
		t.Fatal("unsaved project stop was lost from memory")
	}
	rememberProjectRefusal(b, up)
	restarted := openProjectTestTracker(t, store)
	if restarted.stateError != nil || !projectRegistrationStopped(&brokerUpstream{projectState: restarted}, b.durable.registrationID) {
		t.Fatal("registration stop did not persist ahead of the child stop")
	}
	if !terminalProjectError(restarted.terminal(fmt.Sprintf("%064x", 0))) || restarted.entries[source].Terminal != "" {
		t.Fatal("partial write lost an existing stop or unexpectedly fit the child stop")
	}
	data, err := os.ReadFile(log.Name())
	if err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(`^client-project-knowledge event=project-knowledge-full entries=\d+ bytes=\d+ removed=\d+\n$`)
	if !line.Match(data) {
		t.Fatal("diagnostic had unexpected fields or repeated the same status")
	}
	for _, message := range []string{out.Message, string(data)} {
		if strings.Contains(message, "asb_") || strings.Contains(message, store.Dir()) || strings.Contains(message, "://") || regexp.MustCompile(`[a-f0-9]{64}`).MatchString(message) {
			t.Fatal("save diagnostic contains private state")
		}
	}
}

func TestProjectKnowledgeLoadErrorDoesNotCreateRegistrationStop(t *testing.T) {
	store, err := clientstate.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectTestFile(store), []byte(strings.Repeat(" ", (64<<10)+1)), 0600); err != nil {
		t.Fatal(err)
	}
	tracker, err := newProjectTracker(store, projectTestScope)
	if err == nil || !strings.HasPrefix(err.Error(), "project-knowledge-oversized:") {
		t.Fatalf("oversized project load = %v", err)
	}
	up := newTestBrokerUpstream(t.Context(), "https://unused.example/mcp")
	defer up.Close()
	up.projectState = tracker
	id := protocol.AttachRequest{SessionID: "synthetic"}
	binding := &ingressBinding{mu: &sync.Mutex{}, durable: &durableRegistration{registrationID: "BBBBBBBBBBBBBBBBBBBBBBBBBB"}}
	srv := &ingressServer{upstream: up, bindings: map[string]*ingressBinding{id.SessionID: binding}}
	_, got := srv.registerAutomatic(t.Context(), id)
	if got != err || projectRegistrationStopped(up, binding.durable.registrationID) {
		t.Fatal("load failure was recorded as a project refusal")
	}
}
