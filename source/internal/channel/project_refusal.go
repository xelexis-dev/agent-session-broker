package channel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/xelexis-dev/agent-session-broker/source/internal/access"
	"github.com/xelexis-dev/agent-session-broker/source/internal/clientstate"
	"github.com/xelexis-dev/agent-session-broker/source/internal/protocol"
)

type projectRefusalError struct {
	code     string
	terminal bool
}

func (e *projectRefusalError) Error() string {
	if e.terminal {
		return e.code + ": The project was deleted or replaced. Check the broker URL, project and token with an administrator, then explicitly call attach_session. The saved registration has been preserved; no new registration was created."
	}
	return e.code + ": The project is temporarily unavailable; the client will retry."
}
func (e *projectRefusalError) Unwrap() error {
	if !e.terminal {
		return &directTransientError{retryAfter: 30 * time.Second}
	}
	return nil
}
func terminalProjectError(err error) bool {
	var p *projectRefusalError
	return errors.As(err, &p) && p.terminal
}
func credentialSource(token string) string { return clientstate.CredentialSource(token) }

const (
	projectSaveFull   = "project-knowledge-full"
	projectSaveFailed = "project-knowledge-save-failed"
)

type projectTracker struct {
	mu         sync.Mutex
	stateError error
	revisions  map[string]uint64
	store      *clientstate.Store
	scope      string
	entries    map[string]clientstate.ProjectKnowledge
	dirty      map[string]bool
	live       map[string]bool
	saveCode   string
}

func newProjectTracker(store *clientstate.Store, scope string) (*projectTracker, error) {
	p := &projectTracker{
		revisions: map[string]uint64{}, store: store, scope: scope,
		entries: map[string]clientstate.ProjectKnowledge{}, dirty: map[string]bool{}, live: map[string]bool{},
	}
	if store != nil {
		entries, err := store.LoadProjectKnowledge(scope)
		if err != nil {
			p.stateError = err
			return p, err
		}
		p.entries = entries
	}
	return p, nil
}

func (p *projectTracker) set(key string, value clientstate.ProjectKnowledge, clear bool) {
	p.entries[key] = value
	p.dirty[key] = p.dirty[key] || clear
	p.live[key] = true
}

func (p *projectTracker) saveLocked() {
	if p.store == nil {
		return
	}
	changes := make(map[string]clientstate.ProjectChange, len(p.dirty))
	for key, clear := range p.dirty {
		changes[key] = clientstate.ProjectChange{Value: p.entries[key], Clear: clear}
	}
	result, err := p.store.SaveProjectKnowledge(p.scope, changes, func(key string) bool { return p.live[key] })
	code := ""
	switch {
	case errors.Is(err, clientstate.ErrProjectKnowledgeFull):
		code = projectSaveFull
	case err != nil:
		code = projectSaveFailed
	}
	if result.Keys != nil {
		for key := range p.dirty {
			if !result.Unsaved[key] {
				delete(p.dirty, key)
			}
		}
		for key, value := range p.entries {
			_, dirty := p.dirty[key]
			if !result.Keys[key] && !p.live[key] && !dirty && value.Terminal == "" {
				delete(p.entries, key)
			}
		}
		if result.Removed > 0 {
			fmt.Fprintf(os.Stderr, "client-project-knowledge event=compacted entries=%d bytes=%d removed=%d\n", result.Entries, result.Bytes, result.Removed)
		}
	}
	if p.saveCode != code {
		event := code
		if event == "" {
			event = "recovered"
		}
		fmt.Fprintf(os.Stderr, "client-project-knowledge event=%s entries=%d bytes=%d removed=%d\n", event, result.Entries, result.Bytes, result.Removed)
		p.saveCode = code
	}
}

func (p *projectTracker) saveMessage() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch p.saveCode {
	case projectSaveFull:
		return "project-knowledge-full: Local project knowledge is full of stop marks and active entries. Recent changes are kept only in this process and are retried on the next save. Stop marks are never removed automatically; see xbroker_docs topic=errors."
	case projectSaveFailed:
		return "project-knowledge-save-failed: Local project knowledge could not be saved. Recent changes are kept only in this process and are retried on the next save."
	default:
		return ""
	}
}

func (p *projectTracker) generation(source string) string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.live[source] = true
	return p.entries[source].GenerationID
}
func (p *projectTracker) hint(source string) string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.live[source] = true
	v := p.entries[source]
	if v.Supported {
		return v.GenerationID
	}
	return ""
}
func (p *projectTracker) versions(source, parent string) (uint64, uint64) {
	if p == nil {
		return 0, 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.revisions[source], p.revisions[parent]
}
func (p *projectTracker) learn(source, parent, generation string, supported bool, expected ...uint64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(expected) == 2 && (p.revisions[source] != expected[0] || p.revisions[parent] != expected[1]) {
		return
	}
	v := p.entries[source]
	if v.Terminal != "" {
		return
	}
	v.Supported = false
	if supported && len(generation) == 26 {
		v.GenerationID = generation
		v.Supported = true
	}
	p.set(source, v, false)
	if parent != "" {
		parentValue := v
		if prior := p.entries[parent]; prior.Terminal != "" {
			parentValue.Terminal = prior.Terminal
		}
		p.set(parent, parentValue, false)
	}
	p.saveLocked()
}
func (p *projectTracker) reset(source string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// Keep prior-generation evidence, but never send it with an explicit recovery.
	p.revisions[source]++
	v := p.entries[source]
	v.Supported = false
	v.Terminal = ""
	p.set(source, v, true)
	p.saveLocked()
}
func (p *projectTracker) terminal(source string) error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stateError != nil {
		return p.stateError
	}
	p.live[source] = true
	v := p.entries[source]
	if v.Terminal != "" {
		return &projectRefusalError{v.Terminal, true}
	}
	return nil
}
func (p *projectTracker) refusal(source string, status int, body []byte) error {
	if p == nil {
		return nil
	}
	var payload protocol.ProjectRefusal
	if json.Unmarshal(body, &payload) != nil || protocol.ProjectRefusalStatus(payload.ErrorCode) != status || status == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.live[source] = true
	v := p.entries[source]
	// A refusal can never teach feature support or a generation.
	if !v.Supported {
		return &directTransientError{retryAfter: 30 * time.Second}
	}
	terminal := payload.ErrorCode == "project_deleted" || (payload.ErrorCode == "project_not_found" && v.GenerationID != "")
	if terminal {
		for key, known := range p.entries {
			if known.Supported && known.GenerationID == v.GenerationID {
				known.Terminal = payload.ErrorCode
				p.set(key, known, false)
			}
		}
		p.saveLocked()
	}
	return &projectRefusalError{payload.ErrorCode, terminal}
}
func (p *projectTracker) initialized(source, parent string, result *mcp.InitializeResult, expected ...uint64) {
	if p == nil {
		return
	}
	generation := ""
	supported := false
	if result != nil && result.Capabilities != nil {
		raw, _ := json.Marshal(result.Capabilities.Experimental[protocol.ProjectRefusalCapability])
		var data struct {
			Generation string `json:"projectGenerationId"`
		}
		if json.Unmarshal(raw, &data) == nil && data.Generation != "" {
			generation = data.Generation
			supported = true
		}
	}
	p.learn(source, parent, generation, supported, expected...)
}
func (p *projectTracker) tokenInfo(source, parent string, info access.TokenInfo, expected ...uint64) {
	p.learn(source, parent, info.ProjectGenerationID, info.ProjectRefusals, expected...)
}
func projectTransientStatus(status int) bool {
	return status == http.StatusNotFound || status == http.StatusGone || status == http.StatusForbidden
}

func (o durableOptions) deviceAuthorizerClient() (*deviceAuthClient, bool) {
	if o.device == nil {
		return nil, false
	}
	a, ok := o.device.authorizer.(*deviceAuthClient)
	return a, ok
}
func (o durableOptions) projectTerminal(b *ingressBinding) error {
	auth, ok := o.deviceAuthorizerClient()
	if !ok {
		return nil
	}
	if b != nil && b.durable != nil && b.durable.session != nil {
		a := b.durable.session
		a.mu.Lock()
		credential := a.state.Credential
		a.mu.Unlock()
		if credential != nil {
			if err := auth.projectState.terminal(credentialSource(credential.AccessToken)); err != nil {
				return err
			}
		}
	}
	return auth.projectState.terminal(auth.projectSource)
}

// A changed admission source cannot inherit a hint or stop bound to its predecessor.
func (o durableOptions) resetSupersededProjectSource(a *sessionAuth) {
	auth, ok := o.deviceAuthorizerClient()
	if !ok {
		return
	}
	current := o.admissionFingerprint()
	if current == "" || a.state.AdmissionFingerprint == current || a.state.Credential == nil {
		return
	}
	previous := credentialSource(a.state.Credential.AccessToken)
	stopped := terminalProjectError(auth.projectState.terminal(previous))
	auth.projectState.reset(previous)
	if stopped {
		a.state.Credential = nil
		a.state.AutoRecovery = nil
		if a.state.Device == nil {
			a.state.Device = &clientstate.DeviceAuthorization{}
		}
		a.state.Device.Status = clientstate.DeviceRejected
	}
}

func projectUpstream(u Upstream) *brokerUpstream {
	if wrapped, ok := u.(*receiveUpstream); ok {
		return projectUpstream(wrapped.Upstream)
	}
	actual, _ := u.(*brokerUpstream)
	return actual
}
func rememberProjectRefusal(b *ingressBinding, u Upstream) {
	actual := projectUpstream(u)
	if actual == nil || actual.projectState == nil {
		return
	}
	b.mu.Lock()
	id := b.durable.registrationID
	b.mu.Unlock()
	if id == "" {
		return
	}
	p := actual.projectState
	p.mu.Lock()
	defer p.mu.Unlock()
	generation := actual.expectedProjectGeneration
	if generation == "" {
		p.live[actual.projectSource] = true
		generation = p.entries[actual.projectSource].GenerationID
	}
	p.set("registration:"+id, clientstate.ProjectKnowledge{GenerationID: generation, Terminal: "project_deleted"}, false)
	p.saveLocked()
}
func resetProjectUpstream(u Upstream) {
	if actual := projectUpstream(u); actual != nil {
		actual.projectState.reset(actual.projectSource)
		actual.projectFailure.Store(nil)
	}
}
func projectRegistrationStopped(u Upstream, id string) bool {
	actual := projectUpstream(u)
	if actual == nil || actual.projectState == nil || id == "" {
		return false
	}
	p := actual.projectState
	p.mu.Lock()
	defer p.mu.Unlock()
	key := "registration:" + id
	p.live[key] = true
	return p.entries[key].Terminal != ""
}

// Explicit recovery of a deleted project's saved proof must never repair by registering anew.
func registerProjectSafe(ctx context.Context, u Upstream, b *ingressBinding, o durableOptions, id protocol.AttachRequest) (protocol.Session, error) {
	b.mu.Lock()
	saved := b.durable.registrationID
	b.mu.Unlock()
	if !projectRegistrationStopped(u, saved) {
		return registerDurable(ctx, u, b, o, id)
	}
	if result, ok := resumeDurable(ctx, u, b, o, id.ChannelID); ok {
		actual := projectUpstream(u)
		p := actual.projectState
		p.mu.Lock()
		p.set("registration:"+saved, clientstate.ProjectKnowledge{}, true)
		p.saveLocked()
		p.mu.Unlock()
		return result, nil
	}
	if ctx.Err() != nil {
		return protocol.Session{}, ctx.Err()
	}
	return protocol.Session{}, &projectRefusalError{code: "project_deleted", terminal: true}
}

// A newly issued child inherits only evidence authenticated for its own admission source.
func (p *projectTracker) inherit(source, parent string) {
	if p == nil || parent == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.live[source], p.live[parent] = true, true
	if _, known := p.entries[source]; known {
		return
	}
	if evidence := p.entries[parent]; evidence.Supported {
		p.set(source, evidence, false)
		p.saveLocked()
	}
}

// Bootstrap errors stay local: discovery must not depend on broker availability.
func (u *brokerUpstream) recordProjectTerminal(err error) {
	var terminal *projectRefusalError
	if errors.As(err, &terminal) && terminal.terminal {
		u.projectFailure.Store(terminal)
	}
}
func projectTerminalUpstream(upstream Upstream) error {
	if actual := projectUpstream(upstream); actual != nil {
		if err := actual.projectState.terminal(actual.projectSource); err != nil {
			return err
		}
		if failure := actual.projectFailure.Load(); failure != nil && failure.terminal {
			return failure
		}
	}
	return nil
}
