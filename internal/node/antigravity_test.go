package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/Miks221/tether-public/internal/antigravity"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
	"github.com/Miks221/tether-public/internal/webpush"

	_ "modernc.org/sqlite"
)

const (
	agID    = "cascade01"
	agToken = "tok-test-xxxxxxxxxxxxxxx"

	// the 2.35.x shape: the Default is the override, not the recommended one
	agConfigData = `{"clientModelConfigs":[
		{"label":"Synthetic Pro","modelOrAlias":{"model":"MODEL_SYNTH_PRO"},"isRecommended":true},
		{"label":"Synthetic Fast","modelOrAlias":{"model":"MODEL_SYNTH_FAST"},"quotaInfo":{"remainingFraction":1}},
		{"label":"Gone","modelOrAlias":{"model":"MODEL_SYNTH_GONE"},"disabled":true}],
		"defaultOverrideModelConfig":{"modelOrAlias":{"model":"MODEL_SYNTH_FAST"}},
		"groupedModels":{},"clientModelSorts":[]}`
	agDefaultModel = `"requestedModel":{"model":"MODEL_SYNTH_FAST"}`
)

type fakeAGHub struct {
	mu           sync.Mutex
	token        string
	traj         map[string]antigravity.TrajectorySummary
	steps        map[string][]antigravity.Step
	models       antigravity.GetModelsResponse
	data         string // GetCascadeModelConfigData's answer
	calls        []string
	bodies       []string
	offsets      []int
	csrfOK       bool
	nextID       string
	sendIdle     int
	afterSend    int
	lastSend     string
	neverRun     bool
	confirmSteps bool
}

func newFakeAGHub(t *testing.T, token string) (*fakeAGHub, int) {
	t.Helper()
	h := &fakeAGHub{
		token:  token,
		traj:   map[string]antigravity.TrajectorySummary{},
		steps:  map[string][]antigravity.Step{},
		nextID: "cascade99",
		data:   agConfigData,
	}
	srv := httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(srv.Close)
	return h, httpPort(t, srv.URL)
}

func (h *fakeAGHub) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	method := strings.TrimPrefix(r.URL.Path, "/exa.language_server_pb.LanguageServerService/")
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, method)
	h.bodies = append(h.bodies, string(body))
	if r.Header.Get("x-codeium-csrf-token") != h.token {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"code":"permission_denied","message":"bad csrf"}`)
		return
	}
	h.csrfOK = true
	w.Header().Set("Content-Type", "application/json")
	switch method {
	case "GetAllCascadeTrajectories":
		if h.lastSend != "" && !h.neverRun && h.sendIdle > 0 {
			h.afterSend++
			if h.afterSend > h.sendIdle {
				s := h.traj[h.lastSend]
				s.Status = "CASCADE_RUN_STATUS_RUNNING"
				h.traj[h.lastSend] = s
				h.sendIdle = 0
			}
		}
		out := antigravity.GetAllTrajectoriesResponse{TrajectorySummaries: h.traj}
		_ = json.NewEncoder(w).Encode(out)
	case "GetCascadeTrajectorySteps":
		var req antigravity.GetStepsRequest
		_ = json.Unmarshal(body, &req)
		h.offsets = append(h.offsets, req.StepOffset)
		steps := h.steps[req.CascadeID]
		if req.StepOffset > 0 && req.StepOffset < len(steps) {
			steps = steps[req.StepOffset:]
		}
		_ = json.NewEncoder(w).Encode(antigravity.GetStepsResponse{Steps: steps})
	case "SendUserCascadeMessage":
		var req antigravity.SendRequest
		_ = json.Unmarshal(body, &req)
		h.lastSend = req.CascadeID
		h.afterSend = 0
		s := h.traj[req.CascadeID]
		if s.TrajectoryID == "" {
			s.TrajectoryID = "traj-" + req.CascadeID
		}
		if h.confirmSteps {
			s.StepCount++
		} else if !h.neverRun && h.sendIdle == 0 {
			s.Status = "CASCADE_RUN_STATUS_RUNNING"
			s.StepCount++
		}
		h.traj[req.CascadeID] = s
		io.WriteString(w, `{}`)
	case "StartCascade":
		id := h.nextID
		h.traj[id] = antigravity.TrajectorySummary{
			TrajectoryID:   "traj-" + id,
			Status:         "CASCADE_RUN_STATUS_IDLE",
			Source:         "CORTEX_TRAJECTORY_SOURCE_INTERACTIVE_CASCADE",
			TrajectoryType: "CORTEX_TRAJECTORY_TYPE_CASCADE",
		}
		_ = json.NewEncoder(w).Encode(antigravity.StartCascadeResponse{CascadeID: id})
	case "CancelCascadeInvocation":
		var req antigravity.CancelRequest
		_ = json.Unmarshal(body, &req)
		s := h.traj[req.CascadeID]
		s.Status = "CASCADE_RUN_STATUS_IDLE"
		s.Interrupted = true
		s.LatestExecutorTerminationReason = "EXECUTOR_TERMINATION_REASON_USER_CANCELED"
		h.traj[req.CascadeID] = s
		io.WriteString(w, `{}`)
	case "HandleCascadeUserInteraction":
		io.WriteString(w, `{}`)
	case "GetCascadeModelConfigs":
		_ = json.NewEncoder(w).Encode(h.models)
	case "GetCascadeModelConfigData":
		if h.data == "" {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"code":"unimplemented","message":"no such method"}`)
			return
		}
		io.WriteString(w, h.data)
	case "GetUserStatus":
		io.WriteString(w, `{"userStatus":{"email":"someone@x.com","planStatus":{"planInfo":{"planName":"Synth","monthlyPromptCredits":100},"availablePromptCredits":40}}}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"code":"unimplemented","message":"no such method"}`)
	}
}

func (h *fakeAGHub) put(s antigravity.TrajectorySummary) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.CascadeID == "" {
		return
	}
	h.traj[s.CascadeID] = s
}

func (h *fakeAGHub) lastBody(method string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.calls) - 1; i >= 0; i-- {
		if h.calls[i] == method {
			return h.bodies[i]
		}
	}
	return ""
}

func (h *fakeAGHub) count(method string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, c := range h.calls {
		if c == method {
			n++
		}
	}
	return n
}

func (h *fakeAGHub) lastOffset() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.offsets) == 0 {
		return -1
	}
	return h.offsets[len(h.offsets)-1]
}

func httpPort(t *testing.T, raw string) int {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	_, p, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(p)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func agNode(t *testing.T, dataDir string) (*Node, *syncBuffer) {
	t.Helper()
	cfg := testConfig(t)
	cfg.Antigravity.DataDir = dataDir
	return newQueueNode(t, cfg)
}

func writeAGHub(t *testing.T, dataDir string, port int, token string) {
	t.Helper()
	dir := filepath.Join(dataDir, "daemon")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"pid": os.Getpid(), "httpPort": port, "httpsPort": port, "lsVersion": "2.35.2", "csrfToken": token,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "hub_"+strconv.Itoa(port)+".json")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
}

func stubAGProcess(t *testing.T) {
	t.Helper()
	prev := antigravity.ProcessOK
	pid := os.Getpid()
	antigravity.ProcessOK = func(p int) bool { return p == pid }
	t.Cleanup(func() { antigravity.ProcessOK = prev })
}

func parentTraj(id, status string) antigravity.TrajectorySummary {
	return antigravity.TrajectorySummary{
		Summary:        "Main chat",
		StepCount:      4,
		CascadeID:      id,
		TrajectoryID:   "traj-" + id,
		Status:         antigravity.Flex(status),
		Source:         "CORTEX_TRAJECTORY_SOURCE_INTERACTIVE_CASCADE",
		TrajectoryType: "CORTEX_TRAJECTORY_TYPE_CASCADE",
		Workspaces:     []antigravity.Workspace{{WorkspaceFolderAbsoluteURI: "file:///tmp/ag-proj"}},
	}
}

func TestAntigravityListSkipsChildren(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	raw, err := os.ReadFile(filepath.Join("..", "antigravity", "testdata", "trajectories.json"))
	if err != nil {
		t.Fatal(err)
	}
	var dump antigravity.GetAllTrajectoriesResponse
	if err := json.Unmarshal(raw, &dump); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.traj = dump.TrajectorySummaries
	h.mu.Unlock()
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)

	res, err := call(t, n, "antigravity.conversations.list", `{"limit":20}`)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res)
	if strings.Contains(string(b), "subagent1") || strings.Contains(string(b), "browser01") {
		t.Fatalf("children listed: %s", b)
	}
	if !strings.Contains(string(b), `"id":"parent01"`) || !strings.Contains(string(b), `"id":"running01"`) {
		t.Fatalf("parents missing: %s", b)
	}
	if strings.Contains(string(b), `"id":"t-`) {
		t.Fatalf("summary trajectoryId used as the conversation id: %s", b)
	}
	if !h.csrfOK {
		t.Fatal("csrf header missing")
	}
}

func TestAntigravityListOffline(t *testing.T) {
	dataDir := t.TempDir()
	writeOfflineSummaries(t, filepath.Join(dataDir, "conversation_summaries.db"))
	n, _ := agNode(t, dataDir)
	res, err := call(t, n, "antigravity.conversations.list", `{"limit":20}`)
	if err != nil {
		t.Fatal(err)
	}
	list, _ := res.([]db.Conversation)
	if len(list) != 1 || list[0].ID != "parent01" || list[0].Title != "Main" {
		t.Fatalf("offline list %+v", res)
	}
	if !list[0].Offline || list[0].Generating {
		t.Fatalf("offline row %+v", list[0])
	}
}

func writeOfflineSummaries(t *testing.T, path string, extra ...string) {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if _, err := sqlDB.Exec(`CREATE TABLE conversation_summaries (
		conversation_id TEXT, title TEXT, last_modified_time INTEGER,
		workspace_uris TEXT, parent_conversation_id TEXT, nesting_depth INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.Exec(`INSERT INTO conversation_summaries VALUES
		('parent01','Main',1730000000,'["file:///tmp/ag-proj"]','',0),
		('child001','Child',1730000001,'[]','parent01',1)`); err != nil {
		t.Fatal(err)
	}
	for _, row := range extra {
		if _, err := sqlDB.Exec(`INSERT INTO conversation_summaries VALUES ` + row); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAntigravityListMergesDBWithHub(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	writeOfflineSummaries(t, filepath.Join(dataDir, "conversation_summaries.db"),
		`('`+agID+`','Db title',1730000005,'["file:///tmp/ag-db"]','',0)`,
		`('browser01','Db browser',1730000006,'[]','',0)`)
	h, port := newFakeAGHub(t, agToken)
	loaded := parentTraj(agID, "CASCADE_RUN_STATUS_RUNNING")
	loaded.Summary = "Hub title"
	loaded.LastModifiedTime = antigravity.FlexTime{Time: time.UnixMilli(1730000009000)}
	h.put(loaded)
	fresh := parentTraj("fresh001", "CASCADE_RUN_STATUS_IDLE")
	fresh.LastModifiedTime = antigravity.FlexTime{Time: time.UnixMilli(1730000010000)}
	h.put(fresh)
	browser := parentTraj("browser01", "CASCADE_RUN_STATUS_IDLE")
	browser.TrajectoryType = "CORTEX_TRAJECTORY_TYPE_BROWSER"
	h.put(browser)
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)

	res, err := call(t, n, "antigravity.conversations.list", `{"limit":20}`)
	if err != nil {
		t.Fatal(err)
	}
	list, _ := res.([]db.Conversation)
	byID := map[string]db.Conversation{}
	var order []string
	for _, c := range list {
		byID[c.ID] = c
		order = append(order, c.ID)
	}
	if strings.Join(order, ",") != "fresh001,"+agID+",parent01" {
		t.Fatalf("rows %v", order)
	}
	if c := byID[agID]; c.Title != "Hub title" || !c.Generating || c.Offline || c.Workspace != "/tmp/ag-proj" || c.LastRowID != 4 {
		t.Fatalf("loaded row %+v", c)
	}
	if c := byID["parent01"]; c.Title != "Main" || c.Offline || c.Generating || c.Status != "completed" {
		t.Fatalf("unloaded db row %+v", c)
	}
	if c := byID["fresh001"]; c.Offline || c.Title != "Main chat" {
		t.Fatalf("hub-only row %+v", c)
	}

	// an unloaded conversation that was idle is not a stop
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	h.mu.Lock()
	delete(h.traj, "fresh001")
	h.mu.Unlock()
	n.pollAntigravity()
	if agHeld(t, n, "fresh001") {
		t.Fatal("an idle conversation leaving the hub's loaded set held its queue")
	}
	if got := inbox.all(); len(got) != 0 {
		t.Fatalf("push for an unloaded idle conversation: %s", inbox.summary())
	}
	res, err = call(t, n, "antigravity.conversations.list", `{"limit":20}`)
	if err != nil {
		t.Fatal(err)
	}
	list, _ = res.([]db.Conversation)
	if len(list) != 2 || list[0].ID != agID || list[1].ID != "parent01" || list[1].Offline {
		t.Fatalf("after unload %+v", list)
	}
}

func TestAntigravityUnloadedConversationReadsIdle(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	writeOfflineSummaries(t, filepath.Join(dataDir, "conversation_summaries.db"),
		`('browser01','Db browser',1730000006,'[]','',0)`)
	h, port := newFakeAGHub(t, agToken)
	browser := parentTraj("browser01", "CASCADE_RUN_STATUS_IDLE")
	browser.TrajectoryType = "CORTEX_TRAJECTORY_TYPE_BROWSER"
	h.put(browser)
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	ctx := context.Background()

	if got := n.agReading(ctx, "parent01"); got != readingIdle {
		t.Fatalf("unloaded conversation on disk: %v", got)
	}
	if got := n.agReading(ctx, "missing1"); got != readingUnknown {
		t.Fatalf("conversation neither loaded nor on disk: %v", got)
	}
	if got := n.agReading(ctx, "browser01"); got != readingUnknown {
		t.Fatalf("filtered hub conversation: %v", got)
	}
	n.ag.mu.Lock()
	n.ag.down = true
	n.ag.mu.Unlock()
	if got := n.agReading(ctx, "parent01"); got != readingUnknown {
		t.Fatalf("hub down: %v", got)
	}
}

func TestAntigravitySendQueuesWhileRunning(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_RUNNING"))
	writeAGHub(t, dataDir, port, agToken)
	n, logs := agNode(t, dataDir)
	n.pollAntigravity()

	res, err := call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"secret prompt must not log"}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"queued":true`) {
		t.Fatalf("want queued, got %s", raw)
	}
	if n.Queue.Len(agID) != 1 {
		t.Fatalf("queue len %d", n.Queue.Len(agID))
	}
	out := logs.String()
	if strings.Contains(out, "secret prompt") || strings.Contains(out, agToken) {
		t.Fatalf("log leaked: %s", out)
	}
}

func TestAntigravityInterruptHoldsQueue(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_RUNNING"))
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	n.pollAntigravity()
	if _, err := call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"later"}`); err != nil {
		t.Fatal(err)
	}
	res, err := call(t, n, "antigravity.conversation.interrupt", `{"id":"`+agID+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"stopped":true`) {
		t.Fatalf("stop %s", raw)
	}
	if !strings.Contains(h.lastBody("CancelCascadeInvocation"), `"cascadeId":"`+agID+`"`) {
		t.Fatalf("cancel body %s", h.lastBody("CancelCascadeInvocation"))
	}
	held, err := n.Queue.Held()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range held {
		if c == agID {
			found = true
		}
	}
	if !found {
		t.Fatalf("queue not held: %v", held)
	}
}

func TestAntigravityNewRefusesHome(t *testing.T) {
	n, _ := agNode(t, t.TempDir())
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	_, err = call(t, n, "antigravity.conversation.new", `{"workspace":`+strconv.Quote(home)+`,"prompt":"hi"}`)
	wantCode(t, err, protocol.CodeBadRequest, "project folder")
}

func TestAntigravityRespond(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	s := parentTraj(agID, "CASCADE_RUN_STATUS_IDLE")
	s.WaitingSteps = []antigravity.StepWithIndex{{
		StepIndex: 3,
		Step: antigravity.Step{
			RequestedInteraction: &antigravity.RequestedInteraction{
				Permission: &antigravity.PermissionSpec{ActionDescription: "Write a file", Reason: "the agent wants to edit"},
			},
		},
	}}
	h.put(s)
	writeAGHub(t, dataDir, port, agToken)
	n, logs := agNode(t, dataDir)
	n.pollAntigravity()

	res, err := call(t, n, "antigravity.interaction.respond", `{"id":"`+agID+`","tool_call_id":"3","option_id":"allow"}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"answered":true`) {
		t.Fatalf("respond %s", raw)
	}
	body := h.lastBody("HandleCascadeUserInteraction")
	if !strings.Contains(body, `"scope":"PERMISSION_SCOPE_ONCE"`) || !strings.Contains(body, `"allow":true`) {
		t.Fatalf("permission body %s", body)
	}
	if !strings.HasPrefix(body, `{"cascadeId":"`+agID+`"`) || !strings.Contains(body, `"interaction":{"trajectoryId":"traj-`+agID+`"`) {
		t.Fatalf("ids in the interaction body %s", body)
	}
	if strings.Contains(logs.String(), "the agent wants") || strings.Contains(logs.String(), agToken) {
		t.Fatalf("log leaked: %s", logs.String())
	}

	s.WaitingSteps = []antigravity.StepWithIndex{{
		StepIndex: 4,
		Step: antigravity.Step{
			RunCommand: &antigravity.RunCommand{ProposedCommandLine: "rm -rf /tmp/scratch"},
			RequestedInteraction: &antigravity.RequestedInteraction{
				RunCommand: json.RawMessage(`{"proposedCommandLine":"rm -rf /tmp/scratch"}`),
			},
		},
	}}
	h.put(s)
	n.pollAntigravity()
	if _, err := call(t, n, "antigravity.interaction.respond", `{"id":"`+agID+`","tool_call_id":"4","option_id":"confirm"}`); err != nil {
		t.Fatal(err)
	}
	cmdBody := h.lastBody("HandleCascadeUserInteraction")
	if !strings.Contains(cmdBody, `"proposedCommandLine":"rm -rf /tmp/scratch"`) || strings.Contains(cmdBody, "submittedCommandLine") {
		t.Fatalf("run-command body %s", cmdBody)
	}

	s.WaitingSteps = []antigravity.StepWithIndex{{
		StepIndex: 5,
		Step: antigravity.Step{
			RequestedInteraction: &antigravity.RequestedInteraction{
				AskQuestion: &antigravity.AskQuestion{Questions: []antigravity.Question{
					{Question: "Color?", Options: []antigravity.QuestionOpt{{ID: "red", Text: "Red"}, {ID: "blue", Text: "Blue"}}},
					{Question: "Size?", Options: []antigravity.QuestionOpt{{ID: "s", Text: "S"}, {ID: "l", Text: "L"}}, IsMultiSelect: true},
				}},
			},
		},
	}}
	h.put(s)
	n.pollAntigravity()
	_, err = call(t, n, "antigravity.interaction.respond", `{"id":"`+agID+`","tool_call_id":"5","answers":[{"option_ids":["nope"]},{"option_ids":["s"]}]}`)
	wantCode(t, err, protocol.CodeBadRequest, "question")
	if _, err := call(t, n, "antigravity.interaction.respond", `{"id":"`+agID+`","tool_call_id":"5","answers":[{"option_ids":["red"]},{"option_ids":["s","l"]}]}`); err != nil {
		t.Fatal(err)
	}
	qBody := h.lastBody("HandleCascadeUserInteraction")
	if !strings.Contains(qBody, `"question":"Color?"`) || !strings.Contains(qBody, `"question":"Size?"`) || !strings.Contains(qBody, `"selectedOptionIds":["red"]`) {
		t.Fatalf("multi-question body %s", qBody)
	}
}

func TestAntigravityModels(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_IDLE"))
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)

	res, err := call(t, n, "antigravity.models", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"id":"MODEL_SYNTH_PRO"`) || strings.Contains(string(raw), "MODEL_SYNTH_GONE") {
		t.Fatalf("models %s", raw)
	}
	if !strings.Contains(string(raw), `{"default":true,"display":"Synthetic Fast","id":"MODEL_SYNTH_FAST"}`) || !strings.Contains(string(raw), `"current":{"model_id":"MODEL_SYNTH_FAST"}`) {
		t.Fatalf("default must be the override, not the recommended one: %s", raw)
	}
	if strings.Count(string(raw), `"default":true`) != 1 {
		t.Fatalf("one default: %s", raw)
	}
	if h.count("GetCascadeModelConfigs") != 0 {
		t.Fatal("old method asked although ConfigData answered")
	}
	_, err = call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"hi","model":"MODEL_SYNTH_GONE"}`)
	wantCode(t, err, protocol.CodeBadRequest, "unknown model")
	_, err = call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"hi","model":"MODEL_SYNTH_PRO","effort":"high"}`)
	wantCode(t, err, protocol.CodeBadRequest, "no effort")
	if _, err := call(t, n, "execution.set", `{"host":"antigravity","mode":"sandbox"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"hi","model":"MODEL_SYNTH_PRO"}`); err != nil {
		t.Fatal(err)
	}
	if body := h.lastBody("SendUserCascadeMessage"); !strings.Contains(body, `"requestedModel":{"model":"MODEL_SYNTH_PRO"}`) {
		t.Fatalf("explicit model body %s", body)
	}
	if !strings.Contains(h.lastBody("SendUserCascadeMessage"), `"toolConfig":{"runCommand":{"autoCommandConfig":{"autoExecutionPolicy":"CASCADE_COMMANDS_AUTO_EXECUTION_PROCEED_IN_SANDBOX"}`) {
		t.Fatal("no sandbox preference")
	}
}

func TestAntigravityModelsFallBackToOldMethod(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.data = `{}`
	h.models = antigravity.GetModelsResponse{ClientModelConfigs: []antigravity.ClientModelConfig{
		{Label: "Old Pro", ModelID: "old-pro", IsRecommended: true, ModelOrAlias: json.RawMessage(`{"model":"MODEL_OLD_PRO"}`)},
		{Label: "Old Gone", ModelID: "old-gone", Disabled: true},
	}}
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	res, err := call(t, n, "antigravity.models", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"current":{"model_id":"old-pro"}`) || strings.Contains(string(raw), "old-gone") {
		t.Fatalf("fallback models %s", raw)
	}
	if h.count("GetCascadeModelConfigData") != 1 || h.count("GetCascadeModelConfigs") != 1 {
		t.Fatalf("calls %v", h.calls)
	}
}

func TestAntigravityEmptyModelSendsTheDefault(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_IDLE"))
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	n.pollAntigravity()

	if _, err := call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"hello"}`); err != nil {
		t.Fatal(err)
	}
	if body := h.lastBody("SendUserCascadeMessage"); !strings.Contains(body, agDefaultModel) {
		t.Fatalf("send without a model must carry the default: %s", body)
	}

	ws := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := call(t, n, "antigravity.conversation.new", `{"workspace":`+strconv.Quote(ws)+`,"prompt":"start"}`)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(res); !strings.Contains(string(raw), `"conversation":"cascade99"`) {
		t.Fatalf("new %s", raw)
	}
	if body := h.lastBody("StartCascade"); !strings.Contains(body, `"requestedModel":"MODEL_SYNTH_FAST"`) {
		t.Fatalf("start body %s", body)
	}
	if body := h.lastBody("SendUserCascadeMessage"); !strings.Contains(body, `"cascadeId":"cascade99"`) || !strings.Contains(body, agDefaultModel) {
		t.Fatalf("first message body %s", body)
	}
}

func TestAntigravityQueuedItemSendsTheDefault(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_RUNNING"))
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	n.pollAntigravity()
	if _, err := call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"later"}`); err != nil {
		t.Fatal(err)
	}
	it, ok, err := n.Queue.Pop(agID)
	if err != nil || !ok {
		t.Fatalf("queued item %v %v", ok, err)
	}
	if it.Model != "" {
		t.Fatalf("item model %q", it.Model)
	}
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_IDLE"))
	n.pollAntigravity()
	if err := n.agQueueDeliver(n.ctx, agID, it); err != nil {
		t.Fatal(err)
	}
	if body := h.lastBody("SendUserCascadeMessage"); !strings.Contains(body, agDefaultModel) {
		t.Fatalf("queued send body %s", body)
	}
}

func TestAntigravityNoDefaultModelSendsNothing(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.data = `{"clientModelConfigs":[{"label":"Synthetic Pro","modelOrAlias":{"model":"MODEL_SYNTH_PRO"}}]}`
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_IDLE"))
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	n.pollAntigravity()

	_, err := call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"hello"}`)
	wantCode(t, err, protocol.CodeUnavailable, "no default model")
	ws := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = call(t, n, "antigravity.conversation.new", `{"workspace":`+strconv.Quote(ws)+`,"prompt":"start"}`)
	wantCode(t, err, protocol.CodeUnavailable, "no default model")
	err = n.agQueueDeliver(n.ctx, agID, queue.Item{ID: "q1", Text: "later"})
	wantCode(t, err, protocol.CodeUnavailable, "no default model")
	if h.count("SendUserCascadeMessage") != 0 || h.count("StartCascade") != 0 {
		t.Fatalf("sent without a model: %v", h.calls)
	}
	if n.Queue.Len(agID) != 0 {
		t.Fatal("refused send was queued")
	}
	if _, err := call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"hello","model":"MODEL_SYNTH_PRO"}`); err != nil {
		t.Fatalf("explicit model still sends: %v", err)
	}
}

func TestAntigravityAskCountsAndPush(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	s := parentTraj(agID, "CASCADE_RUN_STATUS_IDLE")
	s.WaitingSteps = []antigravity.StepWithIndex{{
		StepIndex: 2,
		Step: antigravity.Step{
			RequestedInteraction: &antigravity.RequestedInteraction{
				Permission: &antigravity.PermissionSpec{ActionDescription: "Run a tool"},
			},
		},
	}}
	h.put(s)
	writeAGHub(t, dataDir, port, agToken)
	n, logs := agNode(t, dataDir)
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	n.pollAntigravity()

	got := n.hostSummary()[hostAntigravity]
	if got.Asking != 1 || got.Generating != 0 {
		t.Fatalf("counts %+v", got)
	}
	pushes := inbox.waitPushes(t, 1)
	if m := pushes[0].msg; m.Type != webpush.KindAsk || m.Host != hostAntigravity || m.Conv != agID {
		t.Fatalf("ask push %+v", m)
	}
	if strings.Contains(logs.String(), "Run a tool") || strings.Contains(logs.String(), agToken) {
		t.Fatalf("log leaked: %s", logs.String())
	}
}

func TestConvPushAntigravityEnds(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_RUNNING"))
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	n.pollAntigravity()
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_IDLE"))
	n.pollAntigravity()
	got := inbox.waitPushes(t, 1)
	if m := got[0].msg; m.Type != webpush.KindDone || m.Host != hostAntigravity || m.Conv != agID || m.ID != "conv:antigravity:"+agID {
		t.Fatalf("done push %+v", m)
	}
}

func TestAntigravityConfigAndStatus(t *testing.T) {
	n, _ := agNode(t, t.TempDir())
	res, err := call(t, n, "antigravity.status", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"enabled":true`) || !strings.Contains(string(raw), `"connected":false`) {
		t.Fatalf("status %s", raw)
	}
}

func TestAntigravitySendIdleThenDone(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.sendIdle = 2
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_IDLE"))
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	n.pollAntigravity()

	if _, err := call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"hello"}`); err != nil {
		t.Fatal(err)
	}
	if n := h.count("SendUserCascadeMessage"); n != 1 {
		t.Fatalf("sends %d", n)
	}
	if got := inbox.all(); len(got) != 0 {
		t.Fatalf("push during send %v", inbox.summary())
	}
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_IDLE"))
	n.pollAntigravity()
	got := inbox.waitPushes(t, 1)
	if m := got[0].msg; m.Type != webpush.KindDone || m.Conv != agID {
		t.Fatalf("done %+v", m)
	}
	if n := h.count("SendUserCascadeMessage"); n != 1 {
		t.Fatalf("queue re-sent %d", n)
	}
}

func TestAntigravitySendUnconfirmed(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.neverRun = true
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_IDLE"))
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	old := agSendWait
	agSendWait = 600 * time.Millisecond
	t.Cleanup(func() { agSendWait = old })
	n.pollAntigravity()

	_, err := call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"hello"}`)
	wantCode(t, err, protocol.CodeUnavailable, "unconfirmed")
	if n := h.count("SendUserCascadeMessage"); n != 1 {
		t.Fatalf("sends %d", n)
	}
	if n.Queue.Len(agID) != 0 {
		t.Fatalf("queued after unconfirmed")
	}
	if got := inbox.all(); len(got) != 0 {
		t.Fatalf("push %s", inbox.summary())
	}
}

func TestAntigravitySendQueuesOnComputerAsk(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	s := parentTraj(agID, "CASCADE_RUN_STATUS_IDLE")
	s.WaitingSteps = []antigravity.StepWithIndex{{
		StepIndex: 7,
		Step: antigravity.Step{RequestedInteraction: &antigravity.RequestedInteraction{
			Elicitation: json.RawMessage(`{"prompt":"x"}`),
		}},
	}}
	h.put(s)
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	n.pollAntigravity()
	res, err := call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"later"}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"queued":true`) {
		t.Fatalf("want queued, got %s", raw)
	}
}

func TestAntigravityReadPagesFromOffset(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	s := parentTraj(agID, "CASCADE_RUN_STATUS_IDLE")
	s.StepCount = 30
	h.put(s)
	steps := make([]antigravity.Step, 30)
	for i := range steps {
		steps[i] = antigravity.Step{Type: "CORTEX_STEP_TYPE_USER_INPUT", Status: "CORTEX_STEP_STATUS_DONE", UserInput: &antigravity.UserInput{Query: "q"}}
	}
	h.mu.Lock()
	h.steps[agID] = steps
	h.mu.Unlock()
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	n.pollAntigravity()
	if _, err := call(t, n, "antigravity.conversation.read", `{"id":"`+agID+`","before_rowid":20,"limit":5}`); err != nil {
		t.Fatal(err)
	}
	if off := h.lastOffset(); off != 14 {
		t.Fatalf("before offset %d want 14", off)
	}
	if _, err := call(t, n, "antigravity.conversation.read", `{"id":"`+agID+`","after_rowid":10,"limit":5}`); err != nil {
		t.Fatal(err)
	}
	if off := h.lastOffset(); off != 10 {
		t.Fatalf("after offset %d want 10", off)
	}
}

func agHeld(t *testing.T, n *Node, id string) bool {
	t.Helper()
	held, err := n.Queue.Held()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range held {
		if c == id {
			return true
		}
	}
	return false
}

func TestAntigravityErrorEndHoldsQueue(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_RUNNING"))
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	n.pollAntigravity()
	if _, err := call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"later"}`); err != nil {
		t.Fatal(err)
	}
	idle := parentTraj(agID, "CASCADE_RUN_STATUS_IDLE")
	idle.LatestExecutorTerminationReason = antigravity.Flex("EXECUTOR_TERMINATION_REASON_ERROR")
	h.put(idle)
	n.pollAntigravity()
	if !agHeld(t, n, agID) {
		t.Fatal("error end must hold the queue")
	}
}

func TestAntigravityVanishWhileGeneratingHoldsQueue(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_RUNNING"))
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	n.pollAntigravity()
	if _, err := call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"later"}`); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	delete(h.traj, agID)
	h.mu.Unlock()
	n.pollAntigravity()
	if !agHeld(t, n, agID) {
		t.Fatal("vanishing while generating must hold the queue")
	}
}

func TestAntigravityListAndPollOneEnd(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_RUNNING"))
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	n.pollAntigravity()
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_IDLE"))
	if _, ok := n.agListNow(); !ok {
		t.Fatal("list")
	}
	n.pollAntigravity()
	got := inbox.waitPushes(t, 1)
	if m := got[0].msg; m.Type != webpush.KindDone || m.Conv != agID {
		t.Fatalf("done %+v", m)
	}
	if all := inbox.all(); len(all) != 1 {
		t.Fatalf("ends %d, want 1: %s", len(all), inbox.summary())
	}
}

func TestAntigravitySendStepCountCompletesTurn(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.confirmSteps = true
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_IDLE"))
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	inbox := newPushInbox(t)
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	pushTo(t, n, inbox, inbox.sub(phone.Device, "/p"))
	n.pollAntigravity()
	if _, err := call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"hello"}`); err != nil {
		t.Fatal(err)
	}
	got := inbox.waitPushes(t, 1)
	if m := got[0].msg; m.Type != webpush.KindDone || m.Conv != agID {
		t.Fatalf("done %+v", m)
	}
	if all := inbox.all(); len(all) != 1 {
		t.Fatalf("ends %d, want 1: %s", len(all), inbox.summary())
	}
}

func TestAntigravityHubDownLoggedOnce(t *testing.T) {
	n, logs := agNode(t, t.TempDir())
	n.pollAntigravity()
	n.pollAntigravity()
	out := logs.String()
	if strings.Count(out, "antigravity hub down") != 1 {
		t.Fatalf("down logs: %s", out)
	}
	if strings.Contains(out, agToken) || strings.Contains(out, "csrf") {
		t.Fatalf("token in log: %s", out)
	}
}

func TestShareAntigravityCreateReadSend(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_IDLE"))
	h.mu.Lock()
	h.steps[agID] = []antigravity.Step{{
		Type: "CORTEX_STEP_TYPE_USER_INPUT", Status: "CORTEX_STEP_STATUS_DONE",
		UserInput: &antigravity.UserInput{Query: "hello from hub"},
	}}
	h.mu.Unlock()
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	stubShareRelay(n)
	n.pollAntigravity()
	if _, err := call(t, n, "execution.set", `{"host":"antigravity","mode":"eager","confirm":true}`); err != nil {
		t.Fatal(err)
	}
	created := createShare(t, n, `{"host":"antigravity","conversation":"`+agID+`","history":"all","mode":"send"}`)
	joinGuest(t, n, created.ID, "ag")
	page, err := n.Do(context.Background(), guestCaller(created.ID), "share.read", json.RawMessage(`{"limit":40}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(page)
	if !strings.Contains(string(raw), "hello from hub") {
		t.Fatalf("read: %s", raw)
	}
	res, err := n.Do(context.Background(), guestCaller(created.ID), "share.send", json.RawMessage(`{"text":"from guest"}`))
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(res)
	if !strings.Contains(string(out), `"sent":true`) && !strings.Contains(string(out), `"queued":true`) {
		t.Fatalf("send: %s", out)
	}
	if strings.Contains(string(out), `"sent":true`) && !strings.Contains(h.lastBody("SendUserCascadeMessage"), "from guest") {
		t.Fatalf("hub did not see the guest text: %s", h.lastBody("SendUserCascadeMessage"))
	}
	if strings.Contains(h.lastBody("SendUserCascadeMessage"), "EAGER") {
		t.Fatal("guest inherited terminal mode")
	}
}

func TestAntigravityReadUsesDiskWhenHubIsDown(t *testing.T) {
	dataDir := t.TempDir()
	writeAGSteps(t, dataDir, agID, "disk text")
	n, _ := agNode(t, dataDir)
	page, err := call(t, n, "antigravity.conversation.read", `{"id":"`+agID+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := page.(agPage)
	if !ok || !got.Offline || len(got.Bubbles) != 1 || got.Bubbles[0].Text != "disk text" || got.Bubbles[0].Role != "user" {
		t.Fatalf("offline page %#v", page)
	}
	_, err = call(t, n, "antigravity.conversation.send", `{"id":"`+agID+`","text":"hello"}`)
	if err == nil || !strings.Contains(err.Error(), agNotRunning) {
		t.Fatalf("send: %v", err)
	}
}

func TestAntigravityReadPrefersHub(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	writeAGSteps(t, dataDir, agID, "disk text")
	h, port := newFakeAGHub(t, agToken)
	h.put(parentTraj(agID, "CASCADE_RUN_STATUS_IDLE"))
	h.mu.Lock()
	h.steps[agID] = []antigravity.Step{{
		Type: "CORTEX_STEP_TYPE_USER_INPUT", Status: "CORTEX_STEP_STATUS_DONE",
		UserInput: &antigravity.UserInput{Query: "hub text"},
	}}
	h.mu.Unlock()
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	page, err := call(t, n, "antigravity.conversation.read", `{"id":"`+agID+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := page.(agPage)
	if !ok || got.Offline || len(got.Bubbles) != 1 || got.Bubbles[0].Text != "hub text" {
		t.Fatalf("online page %#v", page)
	}
}

func writeAGSteps(t *testing.T, dataDir, id, text string) {
	t.Helper()
	dir := filepath.Join(dataDir, "conversations")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, id+".db")
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if _, err := sqlDB.Exec(`CREATE TABLE steps (
		idx INTEGER PRIMARY KEY, step_type INTEGER, status INTEGER,
		metadata BLOB, step_payload BLOB, step_format INTEGER)`); err != nil {
		t.Fatal(err)
	}
	inner := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), text)
	payload := protowire.AppendBytes(protowire.AppendTag(nil, 19, protowire.BytesType), inner)
	if _, err := sqlDB.Exec(`INSERT INTO steps (idx, step_type, status, step_payload, step_format) VALUES (0, 14, 3, ?, 0)`, payload); err != nil {
		t.Fatal(err)
	}
}

// A permission or command cut to fit says so, and only its refusal goes
// through.
func TestAntigravityShortenedRejectOnly(t *testing.T) {
	stubAGProcess(t)
	dataDir := t.TempDir()
	h, port := newFakeAGHub(t, agToken)
	s := parentTraj(agID, "CASCADE_RUN_STATUS_IDLE")
	long := strings.Repeat("x", 900)
	s.WaitingSteps = []antigravity.StepWithIndex{
		{StepIndex: 3, Step: antigravity.Step{RequestedInteraction: &antigravity.RequestedInteraction{
			Permission: &antigravity.PermissionSpec{ActionDescription: "Write a file", Reason: long},
		}}},
		{StepIndex: 4, Step: antigravity.Step{
			RunCommand:           &antigravity.RunCommand{ProposedCommandLine: long},
			RequestedInteraction: &antigravity.RequestedInteraction{RunCommand: json.RawMessage(`{}`)},
		}},
		{StepIndex: 5, Step: antigravity.Step{RequestedInteraction: &antigravity.RequestedInteraction{
			Permission: &antigravity.PermissionSpec{ActionDescription: "Read a file", Reason: "short"},
		}}},
	}
	h.put(s)
	writeAGHub(t, dataDir, port, agToken)
	n, _ := agNode(t, dataDir)
	n.pollAntigravity()
	n.ag.mu.Lock()
	cut := map[string]bool{}
	for _, a := range n.ag.asks[agID] {
		cut[a.ToolCallID] = a.Shortened
	}
	n.ag.mu.Unlock()
	if !cut["3"] || !cut["4"] || cut["5"] {
		t.Fatalf("shortened %v", cut)
	}
	for _, args := range []string{
		`{"id":"` + agID + `","tool_call_id":"3","option_id":"allow"}`,
		`{"id":"` + agID + `","tool_call_id":"4","option_id":"confirm"}`,
	} {
		_, err := call(t, n, "antigravity.interaction.respond", args)
		wantCode(t, err, protocol.CodeBadRequest, "")
	}
	if strings.Contains(h.lastBody("HandleCascadeUserInteraction"), `"allow":true`) || strings.Contains(h.lastBody("HandleCascadeUserInteraction"), `"confirm":true`) {
		t.Fatalf("a cut card was approved: %s", h.lastBody("HandleCascadeUserInteraction"))
	}
	if _, err := call(t, n, "antigravity.interaction.respond", `{"id":"`+agID+`","tool_call_id":"3","option_id":"deny"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, "antigravity.interaction.respond", `{"id":"`+agID+`","tool_call_id":"4","option_id":"skip"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, "antigravity.interaction.respond", `{"id":"`+agID+`","tool_call_id":"5","option_id":"allow"}`); err != nil {
		t.Fatal(err)
	}
}
