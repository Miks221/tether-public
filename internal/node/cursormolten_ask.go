package node

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/protocol"
)

// moltenModesHook, when set, replaces the version's mode list. Production
// leaves it nil. A test sets it to describe a mode the registry does not
// ship, without writing that mode into the version package.
var moltenModesHook func() []adapters.Mode

// A Molten interaction is answered once. The card id is an HMAC of the
// session and the daemon's interaction id, so the page never has to show
// that id. Anything the catalog does not name, a field that does not fit,
// or a snapshot that cannot be read becomes a local-only card: the phrase
// only, and an answer is not sent. Question, form, auth, plan and the
// non-shell operation names are filled in by the version catalog; their
// captured instances are still 待实测.

const (
	moltenFieldMax = 4000
	moltenCardMax  = 16000
	moltenFormMax  = 32 << 10
	moltenCardCap  = 256
	moltenWatchCap = 32
	moltenCardTTL  = 30 * time.Minute

	moltenReasonLocal = "请在电脑上处理"
	moltenReasonPlan  = "打开电脑上 Cursor 的 Agents 窗口后会自动处理"
	moltenReasonSnap  = "有待答交互，请在电脑上处理"
	moltenHeadShell   = "Shell 命令待批准"
	moltenHeadAsk     = "有待回答的提问"

	kindShell  = "shell"
	kindWrite  = "write"
	kindRead   = "read"
	kindDelete = "delete"
	kindMCP    = "mcp"
	kindForm   = "form"
	kindSearch = "search"
	kindFetch  = "fetch"
	kindImage  = "image"
	kindMode   = "mode"
	kindPlan   = "plan"
	kindAuth   = "auth"
	kindSCM    = "scm"
	kindAsk    = "ask"
	kindLocal  = "local"

	replyNone     = "none"
	replyExec     = "exec"
	replyDecision = "decision"
	replyForm     = "form"
	replyAsk      = "ask"
)

// moltenView is one interaction card on conversation.read. A question is
// not one of these; it is a CursorAsk.
type moltenView struct {
	Card      string        `json:"card"`
	Kind      string        `json:"kind"`
	Title     string        `json:"title,omitempty"`
	Fields    []moltenField `json:"fields,omitempty"`
	Actions   []string      `json:"actions,omitempty"`
	LocalOnly bool          `json:"local_only,omitempty"`
	Reason    string        `json:"reason,omitempty"`
	Escalates bool          `json:"escalates,omitempty"`
}

type moltenField struct {
	Label   string `json:"label"`
	Value   string `json:"value"`
	Mono    bool   `json:"mono,omitempty"`
	Lines   int    `json:"lines,omitempty"`
	Escaped bool   `json:"escaped,omitempty"`
	// raw is a nested argument kept as JSON text. It is emitted as a JSON
	// value so a nested object is still the object, not an escaped string.
	raw bool `json:"-"`
}

func (f moltenField) MarshalJSON() ([]byte, error) {
	val := any(f.Value)
	if f.raw {
		val = json.RawMessage(f.Value)
	}
	body := struct {
		Label   string `json:"label"`
		Value   any    `json:"value"`
		Mono    bool   `json:"mono,omitempty"`
		Lines   int    `json:"lines,omitempty"`
		Escaped bool   `json:"escaped,omitempty"`
	}{f.Label, val, f.Mono, f.Lines, f.Escaped}
	return json.Marshal(body)
}

type formProp struct {
	name, typ string
	enum      []string
	required  bool
}

type moltenReply struct {
	kind       string
	mode       string
	response   string
	rejectOnly bool
	props      []formProp
}

type moltenParsed struct {
	iid      string
	qid      uint32 // the query's number; 0 is left out on both sides
	digest   string
	view     moltenView
	ask      *CursorAsk
	reply    moltenReply
	headline string
	local    bool
	mcp      *moltenMCP
}

// moltenMCP is an MCP approval's tool as Cursor names it, kept apart from
// the shown fields to decide who may answer it.
type moltenMCP struct {
	server, tool string
	destructive  bool
	args         json.RawMessage // the call's arguments as they came; nil for none
}

type moltenCard struct {
	conv, iid, id, digest, kind, headline string
	qid                                   uint32
	view                                  moltenView
	ask                                   *CursorAsk
	reply                                 moltenReply
	local                                 bool
	mcp                                   *moltenMCP
	seen                                  time.Time
	announced                             bool
	done                                  bool
	sending                               bool
	told                                  bool // the phone was told this card is no longer waiting
}

type moltenNote struct {
	conv, action, card, text, class string
}

// noteClass is an exec approval or a question. The log and the push use it;
// a shell, write, read, delete or mcp approval is not a question.
func noteClass(c *moltenCard) string {
	if c == nil {
		return askClass
	}
	if c.ask != nil || c.kind == kindAsk || c.reply.mode == replyAsk {
		return askClass
	}
	switch c.kind {
	case kindShell, kindWrite, kindRead, kindDelete, kindMCP:
		return adapters.ClassApproval
	}
	if c.reply.mode == replyExec {
		return adapters.ClassApproval
	}
	return askClass
}

// moltenTable is the in-memory card table. It has its own lock; the control
// lock is not held across a daemon call, and this lock is not held across one
// either.
type moltenTable struct {
	once  sync.Once
	mu    sync.Mutex
	salt  [32]byte
	ready bool
	order []string
	by    map[string]*moltenCard
	// tombs remembers a card id after it was answered, until moltenCardTTL.
	// The live row can leave the table; the same id must not become
	// answerable again while the tomb is in date.
	tombs map[string]time.Time
	// gone runs, with the lock held, for a card that was answered or left
	// the table; it must not take this lock.
	gone func(conv, id string)
}

// dropLocked removes a row and tells gone.
func (t *moltenTable) dropLocked(id string) {
	if c := t.by[id]; c != nil && t.gone != nil {
		t.gone(c.conv, id)
	}
	delete(t.by, id)
}

func (t *moltenTable) init() {
	t.by = map[string]*moltenCard{}
	t.tombs = map[string]time.Time{}
	if _, err := rand.Read(t.salt[:]); err != nil {
		return
	}
	t.ready = true
}

func (n *Node) moltenCards() *moltenTable {
	if n == nil || n.mx == nil {
		return nil
	}
	return &n.mx.cards
}

func (t *moltenTable) use() bool {
	if t == nil {
		return false
	}
	t.once.Do(t.init)
	return t.ready
}

func moltenCardID(salt []byte, conv, iid string) string {
	mac := hmac.New(sha256.New, salt)
	mac.Write([]byte(conv))
	mac.Write([]byte{0})
	mac.Write([]byte(iid))
	enc := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(mac.Sum(nil)))
	if len(enc) < 22 {
		return ""
	}
	id := "mi" + enc[:22]
	if !validCardID(id) {
		return ""
	}
	return id
}

func utf16Units(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func yesNo(v bool) string {
	if v {
		return "是"
	}
	return "否"
}

func blankText(s string) bool {
	return strings.TrimSpace(s) == ""
}

func canonicalJSON(raw json.RawMessage) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return string(bytes.TrimSpace(raw))
	}
	b, err := json.Marshal(v)
	if err != nil {
		return string(bytes.TrimSpace(raw))
	}
	return string(b)
}

func rawMap(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if !rawPresent(raw) {
		return nil, false
	}
	// encoding/json keeps the last duplicate key. A card built from that
	// would approve a value the snapshot also stated differently.
	if dup, err := duplicateJSONKeys(raw); err != nil || dup {
		return nil, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

// duplicateJSONKeys reports whether any object in raw, at any depth, repeats
// a key. Arrays reuse a key in different elements; that is not a repeat.
func duplicateJSONKeys(raw []byte) (bool, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	type frame struct {
		obj       bool
		keys      map[string]struct{}
		expectKey bool
	}
	var stack []frame
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			// The document ended inside an object or array. That is truncated
			// input, not a finished value that happened to have no repeats.
			if len(stack) != 0 {
				return false, errors.New("json")
			}
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{':
				stack = append(stack, frame{obj: true, keys: map[string]struct{}{}, expectKey: true})
			case '[':
				stack = append(stack, frame{})
			case '}', ']':
				if len(stack) == 0 {
					return false, errors.New("json")
				}
				stack = stack[:len(stack)-1]
				if n := len(stack); n > 0 && stack[n-1].obj {
					stack[n-1].expectKey = true
				}
			}
			continue
		}
		if n := len(stack); n > 0 && stack[n-1].obj && stack[n-1].expectKey {
			key, ok := tok.(string)
			if !ok {
				return false, errors.New("json")
			}
			if _, seen := stack[n-1].keys[key]; seen {
				return true, nil
			}
			stack[n-1].keys[key] = struct{}{}
			stack[n-1].expectKey = false
			continue
		}
		if n := len(stack); n > 0 && stack[n-1].obj {
			stack[n-1].expectKey = true
		}
	}
}

// duplicateDirectKeys reports whether the top-level object repeats one of
// its own keys. Nested objects are not inspected: a repeat inside an item
// closes that card when the item is read, and closing the frame would drop
// every other card in the same snapshot.
func duplicateDirectKeys(raw []byte) (bool, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return false, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return false, errors.New("json")
	}
	seen := map[string]struct{}{}
	depth := 1
	expectKey := true
	for {
		tok, err = dec.Token()
		if err != nil {
			return false, err
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{', '[':
				if depth == 1 && expectKey {
					return false, errors.New("json")
				}
				depth++
			case '}', ']':
				if depth == 1 && !expectKey {
					return false, errors.New("json")
				}
				depth--
				if depth == 0 {
					if d != '}' {
						return false, errors.New("json")
					}
					return false, nil
				}
				if depth == 1 {
					expectKey = true
				}
			}
			continue
		}
		if depth == 1 && expectKey {
			key, ok := tok.(string)
			if !ok {
				return false, errors.New("json")
			}
			if _, ok := seen[key]; ok {
				return true, nil
			}
			seen[key] = struct{}{}
			expectKey = false
			continue
		}
		if depth == 1 {
			expectKey = true
		}
	}
}

func takeRaw(m map[string]json.RawMessage, key string) (json.RawMessage, bool) {
	raw, ok := m[key]
	if ok {
		delete(m, key)
	}
	return raw, ok
}

// takeString reports whether the key was present and whether the value was
// a string or null. A present value of the wrong JSON type is not ok.
func takeString(m map[string]json.RawMessage, key string) (string, bool, bool) {
	raw, ok := m[key]
	if !ok {
		return "", false, true
	}
	delete(m, key)
	if string(bytes.TrimSpace(raw)) == "null" {
		return "", true, true
	}
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", true, false
	}
	return s, true, true
}

func takeBool(m map[string]json.RawMessage, key string) (bool, bool, bool) {
	raw, ok := m[key]
	if !ok {
		return false, false, true
	}
	delete(m, key)
	if string(bytes.TrimSpace(raw)) == "null" {
		return false, true, false
	}
	var b bool
	if json.Unmarshal(raw, &b) != nil {
		return false, true, false
	}
	return b, true, true
}

func takeNumber(m map[string]json.RawMessage, key string) (string, bool, bool) {
	raw, ok := m[key]
	if !ok {
		return "", false, true
	}
	delete(m, key)
	if string(bytes.TrimSpace(raw)) == "null" {
		return "", true, true
	}
	var n json.Number
	if len(raw) == 0 || raw[0] == '"' || json.Unmarshal(raw, &n) != nil {
		return "", true, false
	}
	return n.String(), true, true
}

func takeStrings(m map[string]json.RawMessage, key string) ([]string, bool, bool) {
	raw, ok := m[key]
	if !ok {
		return nil, false, true
	}
	delete(m, key)
	if string(bytes.TrimSpace(raw)) == "null" {
		return nil, true, true
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		return nil, true, false
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		var s string
		if len(item) == 0 || item[0] != '"' || json.Unmarshal(item, &s) != nil {
			return nil, true, false
		}
		out = append(out, s)
	}
	return out, true, true
}

func moltenRefused(iid, digest string) moltenParsed {
	return moltenParsed{
		iid: iid, digest: digest, local: true, headline: moltenReasonLocal,
		view:  moltenView{Kind: kindLocal, LocalOnly: true, Reason: moltenReasonLocal},
		reply: moltenReply{mode: replyNone, kind: kindLocal},
	}
}

type draft struct {
	kind, title, reason string
	fields              []moltenField
	actions             []string
	ask                 *CursorAsk
	local, bad          bool
	escalates           bool
	units               int
}

func (d *draft) fail() {
	d.bad = true
	d.local = true
	d.fields = nil
	d.actions = nil
	d.ask = nil
	d.escalates = false
	d.reason = moltenReasonLocal
}

// markEscaped closes the card and leaves one escaped field. The offending
// name is not copied onto the page: a name past the field cap must not be
// truncated into a still-readable secret.
func (d *draft) markEscaped() {
	d.fail()
	d.fields = []moltenField{{Label: "参数", Value: moltenReasonLocal, Escaped: true}}
}

func (d *draft) add(label, value string, mono bool) {
	if d.bad || value == "" {
		return
	}
	if !utf8.ValidString(value) || utf16Units(value) > moltenFieldMax {
		d.fail()
		return
	}
	shown, esc, lines := escapeVisible(value)
	n := utf16Units(shown)
	if n > moltenFieldMax || d.units+n > moltenCardMax {
		d.fail()
		return
	}
	f := moltenField{Label: label, Value: shown, Mono: mono, Escaped: esc}
	if lines > 1 {
		f.Lines = lines
	}
	d.fields = append(d.fields, f)
	d.units += n
}

// addArg escapes a parameter or form-field name before it becomes a label.
// A name past the field cap, or a name that would push the card past its
// cap, closes the whole card and marks the field escaped.
func (d *draft) addArg(name, value string, mono bool) {
	if d.bad {
		return
	}
	if !utf8.ValidString(name) {
		d.markEscaped()
		return
	}
	shown, esc, _ := escapeVisible(name)
	nameUnits := utf16Units(shown)
	if utf16Units(name) > moltenFieldMax || nameUnits > moltenFieldMax || d.units+nameUnits > moltenCardMax {
		d.markEscaped()
		return
	}
	d.units += nameUnits
	before := len(d.fields)
	d.add(shown, value, mono)
	if d.bad {
		return
	}
	if len(d.fields) == before {
		d.units -= nameUnits
		return
	}
	if esc {
		d.fields[len(d.fields)-1].Escaped = true
	}
}

// addJSON shows an object or array argument. The text is already escaped
// at its string leaves and must stay valid JSON; escaping it again would
// make the page fail to encode while the card could still be approved.
func (d *draft) addJSON(name, js string, leafEscaped bool) {
	if d.bad {
		return
	}
	if !utf8.ValidString(name) || !utf8.ValidString(js) || !json.Valid([]byte(js)) {
		d.fail()
		return
	}
	shown, nameEsc, _ := escapeVisible(name)
	nameUnits := utf16Units(shown)
	n := utf16Units(js)
	if utf16Units(name) > moltenFieldMax || nameUnits > moltenFieldMax || n > moltenFieldMax || d.units+nameUnits+n > moltenCardMax {
		if nameUnits > moltenFieldMax || utf16Units(name) > moltenFieldMax {
			d.markEscaped()
			return
		}
		d.fail()
		return
	}
	d.units += nameUnits + n
	d.fields = append(d.fields, moltenField{
		Label: shown, Value: js, Mono: true, Escaped: nameEsc || leafEscaped, raw: true,
	})
}

func (d *draft) parsed(iid, digest, headline string, reply moltenReply) moltenParsed {
	if d.bad || d.local {
		return moltenParsed{
			iid: iid, digest: digest, local: true, headline: moltenReasonLocal,
			view: moltenView{
				Kind: d.kind, LocalOnly: true, Reason: moltenReasonLocal,
				Fields: append([]moltenField(nil), d.fields...),
			},
			reply: moltenReply{mode: replyNone, kind: d.kind},
		}
	}
	view := moltenView{Kind: d.kind, Title: d.title, Fields: d.fields, Reason: d.reason, Escalates: d.escalates}
	if len(d.actions) > 0 {
		view.Actions = append([]string(nil), d.actions...)
	}
	return moltenParsed{iid: iid, digest: digest, view: view, ask: d.ask, reply: reply, headline: headline}
}

func hideRune(r rune) bool {
	switch {
	case r < 0x20 || r == 0x7f:
		return true
	case r >= 0x80 && r <= 0x9f:
		return true
	case r == 0x061c || r == 0x200e || r == 0x200f:
		return true
	case r >= 0x202a && r <= 0x202e:
		return true
	case r >= 0x2066 && r <= 0x2069:
		return true
	case r == 0x00ad || r == 0x180e || r == 0xfeff:
		return true
	case r >= 0x200b && r <= 0x200d:
		return true
	case r >= 0x2060 && r <= 0x2064:
		return true
	case r == 0x2028 || r == 0x2029:
		return true
	case r == 0x115f || r == 0x1160 || r == 0x3164 || r == 0xffa0:
		return true
	case r >= 0xfff9 && r <= 0xfffb:
		return true
	case r >= 0xe0000 && r <= 0xe007f:
		return true
	default:
		return false
	}
}

func escapeVisible(s string) (string, bool, int) {
	var b strings.Builder
	esc := false
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case hideRune(r):
			esc = true
			fmt.Fprintf(&b, `\u{%04X}`, r)
		default:
			b.WriteRune(r)
		}
	}
	shown := b.String()
	lines := 1
	if strings.Contains(shown, "\n") {
		lines = strings.Count(shown, "\n") + 1
	}
	return shown, esc, lines
}

func moltenModes(b *adapters.Bundle) []adapters.Mode {
	if moltenModesHook != nil {
		return moltenModesHook()
	}
	if b == nil {
		return nil
	}
	return b.Modes
}

func moltenMode(b *adapters.Bundle, id string) (adapters.Mode, bool) {
	for _, m := range moltenModes(b) {
		if m.ID == id {
			return m, true
		}
	}
	return adapters.Mode{}, false
}

func parseItem(b *adapters.Bundle, raw json.RawMessage, index int) moltenParsed {
	digest := canonicalJSON(raw)
	obj, ok := rawMap(raw)
	if !ok {
		return moltenRefused(fmt.Sprintf("unset-%d", index), digest)
	}
	iid, _, iidOK := takeString(obj, b.Interact.ID)
	if !iidOK {
		return moltenRefused(fmt.Sprintf("unset-%d", index), digest)
	}
	if iid == "" {
		iid = fmt.Sprintf("unset-%d", index)
	}
	if _, _, turnOK := takeString(obj, b.Interact.Turn); !turnOK {
		return moltenRefused(iid, digest)
	}
	for _, key := range b.Interact.Reply {
		if _, ok := obj[key]; ok {
			return moltenRefused(iid, digest)
		}
	}
	_, hasExec := obj[b.Exec.Key]
	_, hasQuery := obj[b.Interact.Query]
	_, hasForm := obj[b.Interact.Form.Key]
	n := 0
	if hasExec {
		n++
	}
	if hasQuery {
		n++
	}
	if hasForm {
		n++
	}
	if n != 1 {
		return moltenRefused(iid, digest)
	}
	for k := range obj {
		if k != b.Exec.Key && k != b.Interact.Query && k != b.Interact.Form.Key {
			return moltenRefused(iid, digest)
		}
	}
	if hasExec {
		raw, _ := takeRaw(obj, b.Exec.Key)
		return parseExec(b, iid, digest, raw)
	}
	if hasForm {
		raw, _ := takeRaw(obj, b.Interact.Form.Key)
		return parseForm(b, iid, digest, raw)
	}
	raw, _ = takeRaw(obj, b.Interact.Query)
	return parseQuery(b, iid, digest, raw)
}

func parseExec(b *adapters.Bundle, iid, digest string, raw json.RawMessage) moltenParsed {
	in := b.Interact
	obj, ok := rawMap(raw)
	if !ok {
		return moltenRefused(iid, digest)
	}
	opRaw, present := takeRaw(obj, in.ExecOp)
	_, _, toolOK := takeString(obj, b.Exec.ToolCall)
	offered, _, offOK := takeStrings(obj, b.Exec.Offered)
	if !present || !toolOK || !offOK || len(obj) != 0 {
		return moltenRefused(iid, digest)
	}
	op, ok := rawMap(opRaw)
	if !ok {
		return moltenRefused(iid, digest)
	}
	typ, typPresent, typOK := takeString(op, in.ExecType)
	if !typOK || !typPresent {
		return moltenRefused(iid, digest)
	}
	branch, kind, answerable := execKind(b, typ)
	if !answerable {
		return moltenRefused(iid, digest)
	}
	detail, present := takeRaw(op, branch)
	if !present || len(op) != 0 {
		return moltenRefused(iid, digest)
	}
	var parsed moltenParsed
	switch kind {
	case kindShell:
		parsed = parseShell(b, iid, digest, detail)
	case kindWrite:
		parsed = parseWrite(b, iid, digest, detail)
	case kindRead:
		parsed = parsePath(b, kindRead, "读取待批准", in.ReadPath, iid, digest, detail)
	case kindDelete:
		parsed = parsePath(b, kindDelete, "删除待批准", in.DeletePath, iid, digest, detail)
	case kindMCP:
		parsed = parseMCP(b, iid, digest, detail)
	default:
		return moltenRefused(iid, digest)
	}
	if parsed.local || len(offered) == 0 {
		return parsed
	}
	parsed.view.Fields = append(parsed.view.Fields, moltenField{
		Label: "可加入允许", Value: strings.Join(offered, "\n"), Mono: true,
	})
	return parsed
}

func execKind(b *adapters.Bundle, typ string) (branch, kind string, ok bool) {
	in := b.Interact
	switch typ {
	case b.Exec.OperationType:
		return in.BranchShell, kindShell, true
	case in.OpWrite:
		return in.BranchWrite, kindWrite, true
	case in.OpRead:
		return in.BranchRead, kindRead, true
	case in.OpDelete:
		return in.BranchDelete, kindDelete, true
	case in.OpMCP:
		return in.BranchMCP, kindMCP, true
	default:
		return "", "", false
	}
}

func parseShell(b *adapters.Bundle, iid, digest string, raw json.RawMessage) moltenParsed {
	sh := b.Interact.Shell
	obj, ok := rawMap(raw)
	if !ok {
		return moltenRefused(iid, digest)
	}
	cmd, cmdPresent, cmdOK := takeString(obj, sh.Command)
	dir, _, dirOK := takeString(obj, sh.WorkingDirectory)
	timeout, _, timeoutOK := takeNumber(obj, sh.Timeout)
	reason, _, reasonOK := takeString(obj, sh.Reason)
	enabled, enPresent, enOK := takeBool(obj, sh.SandboxEnabled)
	available, avPresent, avOK := takeBool(obj, sh.SandboxAvailable)
	denied, _, deniedOK := takeStrings(obj, sh.NotAllowed)
	_, _, allowOK := takeBool(obj, sh.Allowlist)
	suggested, _, sugOK := takeStrings(obj, sh.Suggested)
	smart, _, smartOK := takeString(obj, sh.SmartReason)
	_, _, reqOK := takeString(obj, sh.SmartRequest)
	hook, _, hookOK := takeString(obj, sh.HookSource)
	if !cmdOK || !dirOK || !timeoutOK || !reasonOK || !enOK || !avOK || !deniedOK || !allowOK || !sugOK || !smartOK || !reqOK || !hookOK || len(obj) != 0 {
		return moltenRefused(iid, digest)
	}
	// A command approval needs the command and both sandbox flags. An empty
	// working directory or reason is still answerable.
	if !cmdPresent || blankText(cmd) || !enPresent || !avPresent {
		return moltenRefused(iid, digest)
	}
	d := draft{kind: kindShell}
	d.add("命令", cmd, true)
	d.add("工作目录", dir, true)
	if enPresent {
		d.add("沙箱启用", yesNo(enabled), false)
	}
	if avPresent {
		d.add("沙箱可用", yesNo(available), false)
	}
	if enPresent && avPresent && !(enabled && available) {
		d.add("将在沙箱外执行", "是", false)
	}
	d.add("超时", timeout, false)
	d.add("原因", reason, false)
	if len(denied) > 0 {
		d.add("不允许的命令", strings.Join(denied, "\n"), true)
	}
	if len(suggested) > 0 {
		d.add("建议允许", strings.Join(suggested, "\n"), true)
	}
	d.add("智能模式", smart, false)
	d.add("来源", hook, false)
	d.actions = []string{"approve", "reject"}
	return d.parsed(iid, digest, moltenHeadShell, moltenReply{kind: kindShell, mode: replyExec})
}

func diffLineCount(diff string) int {
	n := 0
	for _, line := range strings.Split(diff, "\n") {
		if line == "" || strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") {
			continue
		}
		if line[0] == '+' || line[0] == '-' {
			n++
		}
	}
	return n
}

func overHidden(s string, present bool) bool {
	return present && utf16Units(s) > moltenFieldMax
}

func parseWrite(b *adapters.Bundle, iid, digest string, raw json.RawMessage) moltenParsed {
	w := b.Interact.Write
	obj, ok := rawMap(raw)
	if !ok {
		return moltenRefused(iid, digest)
	}
	path, pathPresent, pathOK := takeString(obj, w.Path)
	reason, _, reasonOK := takeString(obj, w.Reason)
	isNew, newPresent, newOK := takeBool(obj, w.IsNewFile)
	diff, diffPresent, diffOK := takeString(obj, w.Diff)
	before, beforePresent, beforeOK := takeString(obj, w.Before)
	after, afterPresent, afterOK := takeString(obj, w.After)
	block, _, blockOK := takeString(obj, w.BlockReason)
	if !pathOK || !reasonOK || !newOK || !diffOK || !beforeOK || !afterOK || !blockOK || len(obj) != 0 {
		return moltenRefused(iid, digest)
	}
	if !pathPresent || blankText(path) || !diffPresent {
		return moltenRefused(iid, digest)
	}
	if overHidden(diff, diffPresent) || overHidden(before, beforePresent) || overHidden(after, afterPresent) {
		return moltenRefused(iid, digest)
	}
	d := draft{kind: kindWrite}
	d.add("路径", path, true)
	if newPresent {
		d.add("新文件", yesNo(isNew), false)
	}
	if diffPresent {
		d.add("改动行数", strconv.Itoa(diffLineCount(diff)), false)
		d.add("字节数", strconv.Itoa(len(diff)), false)
	}
	d.add("原因", reason, false)
	d.add("拦截原因", block, false)
	d.actions = []string{"approve", "reject"}
	return d.parsed(iid, digest, "写入待批准", moltenReply{kind: kindWrite, mode: replyExec})
}

func parsePath(b *adapters.Bundle, kind, headline, pathKey, iid, digest string, raw json.RawMessage) moltenParsed {
	obj, ok := rawMap(raw)
	if !ok {
		return moltenRefused(iid, digest)
	}
	path, pathPresent, pathOK := takeString(obj, pathKey)
	if !pathOK || !pathPresent || blankText(path) || len(obj) != 0 {
		return moltenRefused(iid, digest)
	}
	d := draft{kind: kind, actions: []string{"approve", "reject"}}
	d.add("路径", path, true)
	return d.parsed(iid, digest, headline, moltenReply{kind: kind, mode: replyExec})
}

func argText(raw json.RawMessage) (string, bool, bool) {
	text, _, escaped, ok := argDisplay(raw)
	return text, escaped, ok
}

// marshalShown encodes a value the page will show. Marshal turns <, > and &
// into \u003c \u003e \u0026, and a decision extra keeps that text as a string, so
// the approver would read the escapes. Encode adds a trailing newline that
// is not part of the value.
func marshalShown(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func argDisplay(raw json.RawMessage) (string, bool, bool, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return "", false, false, false
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return "", false, false, false
		}
		return s, false, false, true
	}
	if raw[0] != '{' && raw[0] != '[' {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var v any
		if dec.Decode(&v) != nil || dec.More() {
			return "", false, false, false
		}
		b, err := marshalShown(v)
		if err != nil {
			return "", false, false, false
		}
		return string(b), false, false, true
	}
	if dup, err := duplicateJSONKeys(raw); err != nil || dup {
		return "", false, false, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return "", false, false, false
	}
	shown, esc, ok := escapeJSONValue(v)
	if !ok {
		return "", false, false, false
	}
	b, err := marshalShown(shown)
	if err != nil || !json.Valid(b) {
		return "", false, false, false
	}
	return string(b), true, esc, true
}

// escapeJSONValue rewrites string leaves so a nested value can be embedded
// as JSON. A key that itself needs escaping cannot be shown safely.
func escapeJSONValue(v any) (any, bool, bool) {
	switch t := v.(type) {
	case nil, bool, json.Number:
		return t, false, true
	case string:
		if !utf8.ValidString(t) {
			return nil, false, false
		}
		shown, esc, _ := escapeVisible(t)
		return shown, esc, true
	case []any:
		out := make([]any, len(t))
		esc := false
		for i, el := range t {
			nv, e, ok := escapeJSONValue(el)
			if !ok {
				return nil, false, false
			}
			esc = esc || e
			out[i] = nv
		}
		return out, esc, true
	case map[string]any:
		out := make(map[string]any, len(t))
		esc := false
		for k, el := range t {
			if !utf8.ValidString(k) {
				return nil, false, false
			}
			if _, keyEsc, _ := escapeVisible(k); keyEsc {
				return nil, false, false
			}
			nv, e, ok := escapeJSONValue(el)
			if !ok {
				return nil, false, false
			}
			esc = esc || e
			out[k] = nv
		}
		return out, esc, true
	default:
		return nil, false, false
	}
}

func parseMCP(b *adapters.Bundle, iid, digest string, raw json.RawMessage) moltenParsed {
	names := b.Interact.MCP
	obj, ok := rawMap(raw)
	if !ok {
		return moltenRefused(iid, digest)
	}
	name, _, nameOK := takeString(obj, names.Name)
	toolName, _, toolOK := takeString(obj, names.ToolName)
	toolTitle, _, titleOK := takeString(obj, names.ToolTitle)
	provider, _, providerOK := takeString(obj, names.Provider)
	destructive, destructivePresent, destructiveOK := takeBool(obj, names.Destructive)
	argsRaw, argsPresent := takeRaw(obj, names.Args)
	source, _, sourceOK := takeString(obj, names.Source)
	reason, _, reasonOK := takeString(obj, names.Reason)
	_, _, allowOK := takeBool(obj, names.Allowlist)
	_, _, entryOK := takeString(obj, names.AllowEntry)
	smart, _, smartOK := takeString(obj, names.SmartReason)
	_, _, reqOK := takeString(obj, names.SmartRequest)
	if !nameOK || !toolOK || !titleOK || !providerOK || !destructiveOK || !sourceOK || !reasonOK || !allowOK || !entryOK || !smartOK || !reqOK || len(obj) != 0 {
		return moltenRefused(iid, digest)
	}
	// The destructive mark is the tool's own and may be absent.
	if blankText(name) || (blankText(toolName) && blankText(toolTitle)) {
		return moltenRefused(iid, digest)
	}
	var args map[string]json.RawMessage
	if argsPresent && string(bytes.TrimSpace(argsRaw)) != "null" {
		var ok bool
		args, ok = rawMap(argsRaw)
		if !ok {
			return moltenRefused(iid, digest)
		}
	}
	tool := toolTitle
	if tool == "" {
		tool = toolName
	}
	// The name of a real card is the provider and the tool joined; the
	// provider alone then says which server it is.
	service := name
	if provider != "" && name == provider+"-"+toolName {
		service = provider
	}
	d := draft{kind: kindMCP, actions: []string{"approve", "reject"}}
	d.add("服务", service, false)
	d.add("工具", tool, false)
	if provider != service {
		d.add("提供者", provider, false)
	}
	if destructivePresent {
		d.add("破坏性", yesNo(destructive), false)
	}
	d.add("原因", reason, false)
	d.add("智能模式", smart, false)
	d.add("来源", source, false)
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		text, asJSON, esc, ok := argDisplay(args[k])
		if !ok {
			return moltenRefused(iid, digest)
		}
		if asJSON {
			d.addJSON(k, text, esc)
			continue
		}
		d.addArg(k, text, true)
	}
	p := d.parsed(iid, digest, "MCP 工具待批准", moltenReply{kind: kindMCP, mode: replyExec})
	// Only a server of the user's own configuration has a name an agent's
	// answer can be matched on.
	server := ""
	if pre := names.UserPrefix; pre != "" && len(provider) > len(pre) && strings.HasPrefix(provider, pre) {
		server = provider[len(pre):]
	}
	p.mcp = &moltenMCP{server: server, tool: toolName, destructive: destructive}
	if args != nil {
		p.mcp.args = slices.Clone(argsRaw)
	}
	return p
}

func parseForm(b *adapters.Bundle, iid, digest string, raw json.RawMessage) moltenParsed {
	names := b.Interact.Form
	obj, ok := rawMap(raw)
	if !ok {
		return moltenRefused(iid, digest)
	}
	schema, schemaPresent, schemaOK := takeString(obj, names.Schema)
	message, _, messageOK := takeString(obj, names.Message)
	if !schemaOK || !messageOK || !schemaPresent || len(obj) != 0 {
		return moltenRefused(iid, digest)
	}
	props, flat := flatSchema(schema)
	if !flat {
		return moltenRefused(iid, digest)
	}
	d := draft{kind: kindForm, actions: []string{"accept", "decline", "cancel"}}
	d.add("说明", message, false)
	for _, p := range props {
		d.addArg(p.name, formLine(p), false)
	}
	return d.parsed(iid, digest, "表单待填写", moltenReply{kind: kindForm, mode: replyForm, props: props})
}

func formLine(p formProp) string {
	kind := map[string]string{
		"string": "字符串", "number": "数字", "integer": "整数", "boolean": "布尔",
	}[p.typ]
	if kind == "" {
		kind = p.typ
	}
	parts := []string{kind}
	if p.required {
		parts = append(parts, "必填")
	}
	if len(p.enum) > 0 {
		parts = append(parts, "枚举 "+strings.Join(p.enum, "、"))
	}
	return strings.Join(parts, "，")
}

func flatSchema(schema string) ([]formProp, bool) {
	if utf16Units(schema) > moltenCardMax {
		return nil, false
	}
	if dup, err := duplicateJSONKeys([]byte(schema)); err != nil || dup {
		return nil, false
	}
	var doc map[string]any
	if json.Unmarshal([]byte(schema), &doc) != nil || doc == nil {
		return nil, false
	}
	for k := range doc {
		if k != "type" && k != "properties" && k != "required" {
			return nil, false
		}
	}
	typ, _ := doc["type"].(string)
	if typ != "object" {
		return nil, false
	}
	required := map[string]bool{}
	if raw, ok := doc["required"]; ok {
		list, ok := raw.([]any)
		if !ok {
			return nil, false
		}
		for _, item := range list {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			required[s] = true
		}
	}
	var props map[string]any
	if raw, ok := doc["properties"]; ok {
		props, ok = raw.(map[string]any)
		if !ok {
			return nil, false
		}
	}
	out := make([]formProp, 0, len(props))
	for name, raw := range props {
		spec, ok := raw.(map[string]any)
		if !ok {
			return nil, false
		}
		for k := range spec {
			if k != "type" && k != "enum" && k != "description" {
				return nil, false
			}
		}
		ptype, _ := spec["type"].(string)
		switch ptype {
		case "string", "number", "integer", "boolean":
		default:
			return nil, false
		}
		var enum []string
		if rawEnum, ok := spec["enum"]; ok {
			if ptype != "string" {
				return nil, false
			}
			list, ok := rawEnum.([]any)
			if !ok {
				return nil, false
			}
			for _, item := range list {
				s, ok := item.(string)
				if !ok {
					return nil, false
				}
				enum = append(enum, s)
			}
		}
		out = append(out, formProp{name: name, typ: ptype, enum: enum, required: required[name]})
	}
	slices.SortFunc(out, func(a, b formProp) int { return strings.Compare(a.name, b.name) })
	return out, true
}

// parseQuery reads one query: its one branch, and from the second query of a
// run on also its number, which the daemon wants back in the answer.
func parseQuery(b *adapters.Bundle, iid, digest string, raw json.RawMessage) moltenParsed {
	in := b.Interact
	obj, ok := rawMap(raw)
	if !ok {
		return moltenRefused(iid, digest)
	}
	var qid uint32
	if num, present := obj[in.QueryID]; present && in.QueryID != "" {
		n, err := strconv.ParseUint(string(num), 10, 32)
		if err != nil {
			return moltenRefused(iid, digest)
		}
		qid = uint32(n)
		delete(obj, in.QueryID)
	}
	if len(obj) != 1 {
		return moltenRefused(iid, digest)
	}
	var key string
	var body json.RawMessage
	for k, v := range obj {
		key, body = k, v
	}
	p := parseBranch(b, iid, digest, key, body)
	if !p.local {
		p.qid = qid
	}
	return p
}

func parseBranch(b *adapters.Bundle, iid, digest, key string, body json.RawMessage) moltenParsed {
	in := b.Interact
	switch key {
	case in.Ask.Query:
		return parseAsk(b, iid, digest, body)
	case in.Search.Query:
		return parseDecision(b, kindSearch, "网页搜索待批准", in.Search, iid, digest, body)
	case in.Fetch.Query:
		return parseDecision(b, kindFetch, "网页抓取待批准", in.Fetch, iid, digest, body)
	case in.Image.Query:
		return parseDecision(b, kindImage, "生成图片待批准", in.Image, iid, digest, body)
	case in.Mode.Query:
		return parseMode(b, iid, digest, body)
	case in.Plan.Query:
		return parsePlan(b, iid, digest, body)
	case in.AuthQuery:
		return parseRejectOnly(b, kindAuth, "MCP 授权待处理", in.AuthAnswer, map[string]string{in.AuthServer: "服务", in.AuthURL: "地址"}, iid, digest, body)
	case in.SCMQuery:
		return parseRejectOnly(b, kindSCM, "代码仓库连接待确认", in.SCMAnswer, map[string]string{in.SCMRepo: "仓库", in.SCMHost: "提供者"}, iid, digest, body)
	default:
		if slices.Contains(in.Cloud, key) {
			return moltenRefused(iid, digest)
		}
		return moltenRefused(iid, digest)
	}
}

func parseAsk(b *adapters.Bundle, iid, digest string, raw json.RawMessage) moltenParsed {
	ask, ok := askFrom(b.Interact.Ask, raw)
	if !ok {
		return moltenRefused(iid, digest)
	}
	return moltenParsed{
		iid: iid, digest: digest, ask: ask, headline: moltenHeadAsk,
		view:  moltenView{Kind: kindAsk},
		reply: moltenReply{kind: kindAsk, mode: replyAsk},
	}
}

func askFrom(names adapters.AskNames, raw json.RawMessage) (*CursorAsk, bool) {
	query, ok := rawMap(raw)
	if !ok {
		return nil, false
	}
	argsRaw, argsPresent := takeRaw(query, names.Args)
	_, _, callOK := takeString(query, names.ToolCall)
	if !argsPresent || !callOK || len(query) != 0 {
		return nil, false
	}
	obj, ok := rawMap(argsRaw)
	if !ok {
		return nil, false
	}
	title, _, titleOK := takeString(obj, names.Title)
	qsRaw, qsPresent := takeRaw(obj, names.Questions)
	_, _, asyncOK := takeBool(obj, names.RunAsync)
	_, _, originOK := takeString(obj, names.AsyncOrigin)
	if !titleOK || !qsPresent || !asyncOK || !originOK || len(obj) != 0 {
		return nil, false
	}
	titleShown, titleText := askShown(title)
	if !titleText {
		return askShell()
	}
	var qs []json.RawMessage
	if json.Unmarshal(qsRaw, &qs) != nil || len(qs) == 0 {
		return nil, false
	}
	if len(qs) > maxAskQuestions {
		return askShell()
	}
	ask := &CursorAsk{Title: titleShown, Questions: []AskQuestion{}}
	n := len(titleShown)
	for _, qraw := range qs {
		qobj, ok := rawMap(qraw)
		if !ok {
			return nil, false
		}
		id, idPresent, idOK := takeString(qobj, names.ID)
		prompt, promptPresent, promptOK := takeString(qobj, names.Prompt)
		markdown, markdownPresent, markdownOK := takeString(qobj, names.Markdown)
		multiple, _, multipleOK := takeBool(qobj, names.Multiple)
		optRaw, optPresent := takeRaw(qobj, names.Options)
		if prompt == "" {
			prompt = markdown
		}
		if !idOK || !promptOK || !markdownOK || !multipleOK || !idPresent || !(promptPresent || markdownPresent) || !optPresent || len(qobj) != 0 {
			return nil, false
		}
		if !askID(id) {
			return nil, false
		}
		promptShown, promptText := askShown(prompt)
		if !promptText {
			return askShell()
		}
		n += len(promptShown)
		var opts []json.RawMessage
		if json.Unmarshal(optRaw, &opts) != nil || len(opts) == 0 {
			return nil, false
		}
		if len(opts) > maxAskOptions {
			return askShell()
		}
		var options []AskOption
		for _, oraw := range opts {
			oobj, ok := rawMap(oraw)
			if !ok {
				return nil, false
			}
			oid, oidPresent, oidOK := takeString(oobj, names.ID)
			label, labelPresent, labelOK := takeString(oobj, names.Label)
			if !oidOK || !labelOK || !oidPresent || !labelPresent || len(oobj) != 0 {
				return nil, false
			}
			if !askID(oid) {
				return nil, false
			}
			labelShown, labelText := askShown(label)
			if !labelText {
				return askShell()
			}
			n += len(labelShown)
			if n > maxAskForm {
				return askShell()
			}
			options = append(options, AskOption{ID: oid, Label: labelShown})
		}
		if n > maxAskForm {
			return askShell()
		}
		ask.Questions = append(ask.Questions, AskQuestion{ID: id, Prompt: promptShown, AllowMultiple: multiple, Options: options})
	}
	return ask, true
}

// askShell is a question that is well formed and too big for the phone.
// It carries no title and no questions.
func askShell() (*CursorAsk, bool) {
	return &CursorAsk{Questions: []AskQuestion{}, Oversize: true}, true
}

// askShown escapes text a question card will display. Length is not a reason
// to drop the question; the form budget does that, and then nothing is sent.
func askShown(s string) (string, bool) {
	if !utf8.ValidString(s) {
		return "", false
	}
	shown, _, _ := escapeVisible(s)
	return shown, true
}

// moltenShown escapes text on a card that is not a question form. The escaped
// form has to fit the field cap; a longer escape closes that card.
func moltenShown(s string) (string, bool) {
	if !utf8.ValidString(s) || utf16Units(s) > moltenFieldMax {
		return "", false
	}
	shown, _, _ := escapeVisible(s)
	if utf16Units(shown) > moltenFieldMax {
		return "", false
	}
	return shown, true
}

func parseDecision(b *adapters.Bundle, kind, headline string, spec adapters.DecisionNames, iid, digest string, raw json.RawMessage) moltenParsed {
	obj, ok := rawMap(raw)
	if !ok {
		return moltenRefused(iid, digest)
	}
	primary, primaryPresent, primaryOK := takeString(obj, spec.Primary)
	if !primaryOK || !primaryPresent || blankText(primary) {
		return moltenRefused(iid, digest)
	}
	known := map[string]adapters.Labeled{}
	for _, extra := range spec.Extra {
		known[extra.Key] = extra
	}
	type extra struct {
		label, text string
		mono        bool
		escaped     bool
	}
	var extras []extra
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		lab, ok := known[k]
		if !ok {
			return moltenRefused(iid, digest)
		}
		text, escaped, ok := argText(obj[k])
		if !ok {
			return moltenRefused(iid, digest)
		}
		extras = append(extras, extra{label: lab.Label, text: text, mono: lab.Mono, escaped: escaped})
	}
	mono := kind == kindFetch
	d := draft{kind: kind, actions: []string{"approve", "reject"}}
	d.add(spec.PrimaryLabel, primary, mono)
	for _, e := range extras {
		before := len(d.fields)
		d.add(e.label, e.text, e.mono)
		if e.escaped && !d.bad && len(d.fields) > before {
			d.fields[len(d.fields)-1].Escaped = true
		}
	}
	return d.parsed(iid, digest, headline, moltenReply{kind: kind, mode: replyDecision, response: spec.Response})
}

func parseMode(b *adapters.Bundle, iid, digest string, raw json.RawMessage) moltenParsed {
	names := b.Interact.Mode
	obj, ok := rawMap(raw)
	if !ok {
		return moltenRefused(iid, digest)
	}
	argsRaw, present := takeRaw(obj, names.Args)
	if !present || len(obj) != 0 {
		return moltenRefused(iid, digest)
	}
	args, ok := rawMap(argsRaw)
	if !ok {
		return moltenRefused(iid, digest)
	}
	target, targetPresent, targetOK := takeString(args, names.Target)
	explanation, _, explanationOK := takeString(args, names.Explanation)
	if !targetOK || !explanationOK || !targetPresent || target == "" || len(args) != 0 {
		return moltenRefused(iid, digest)
	}
	mode, ok := moltenMode(b, target)
	if !ok || mode.Name == "" {
		return moltenRefused(iid, digest)
	}
	d := draft{kind: kindMode, actions: []string{"approve", "reject"}, escalates: mode.Autonomy == adapters.AutonomyEdits}
	d.add("目标模式", mode.Name, false)
	d.add("说明", explanation, false)
	return d.parsed(iid, digest, "切换模式待确认", moltenReply{kind: kindMode, mode: replyDecision, response: names.Response})
}

func parsePlan(b *adapters.Bundle, iid, digest string, raw json.RawMessage) moltenParsed {
	names := b.Interact.Plan
	obj, ok := rawMap(raw)
	if !ok {
		return moltenRefused(iid, digest)
	}
	name, _, nameOK := takeString(obj, names.Name)
	overview, _, overviewOK := takeString(obj, names.Overview)
	stepsRaw, _ := takeRaw(obj, names.Steps)
	if !nameOK || !overviewOK || len(obj) != 0 {
		return moltenRefused(iid, digest)
	}
	var steps []json.RawMessage
	if rawPresent(stepsRaw) {
		if json.Unmarshal(stepsRaw, &steps) != nil {
			return moltenRefused(iid, digest)
		}
	}
	for _, step := range steps {
		var text string
		if len(step) == 0 || step[0] != '"' || json.Unmarshal(step, &text) != nil || utf16Units(text) > moltenFieldMax {
			return moltenRefused(iid, digest)
		}
	}
	d := draft{kind: kindPlan, reason: moltenReasonPlan}
	d.add("名称", name, false)
	d.add("概述", overview, false)
	d.add("条目数", strconv.Itoa(len(steps)), false)
	return d.parsed(iid, digest, moltenReasonPlan, moltenReply{kind: kindPlan, mode: replyNone})
}

func parseRejectOnly(b *adapters.Bundle, kind, headline, response string, labels map[string]string, iid, digest string, raw json.RawMessage) moltenParsed {
	if _, ok := rejectSpec(b, response); !ok {
		return moltenRefused(iid, digest)
	}
	obj, ok := rawMap(raw)
	if !ok {
		return moltenRefused(iid, digest)
	}
	shown := make([]struct{ label, value string }, 0, len(labels))
	for key, label := range labels {
		value, _, good := takeString(obj, key)
		if !good {
			return moltenRefused(iid, digest)
		}
		if value != "" {
			shown = append(shown, struct{ label, value string }{label, value})
		}
	}
	if len(obj) != 0 {
		return moltenRefused(iid, digest)
	}
	slices.SortFunc(shown, func(a, b struct{ label, value string }) int { return strings.Compare(a.label, b.label) })
	d := draft{kind: kind, actions: []string{"reject"}}
	for _, f := range shown {
		d.add(f.label, f.value, strings.Contains(f.value, "://"))
	}
	return d.parsed(iid, digest, headline, moltenReply{kind: kind, mode: replyDecision, response: response, rejectOnly: true})
}

func rejectSpec(b *adapters.Bundle, response string) (adapters.RejectOnly, bool) {
	for _, r := range b.RejectOnly {
		if r.Response == response && r.Rejected != "" && r.ReasonField != "" && r.Reason != "" {
			return r, true
		}
	}
	return adapters.RejectOnly{}, false
}

type fetchKind int

const (
	fetchItems fetchKind = iota
	fetchEmpty
	fetchKeep
	fetchOversize
	fetchClosed
)

func splitFrame(b *adapters.Bundle, raw json.RawMessage) ([]json.RawMessage, fetchKind) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" || string(raw) == "{}" {
		return nil, fetchEmpty
	}
	// encoding/json keeps the last copy of a repeated key. A latter payload
	// that still parses would be approvable. Only this object's own keys
	// count; the same scan runs on the snapshot wrapper below.
	if dup, err := duplicateDirectKeys(raw); err == nil && dup {
		return nil, fetchClosed
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || top == nil {
		return nil, fetchKeep
	}
	// The first frame's known key is the snapshot name from the catalog.
	// A later state frame is not part of this read. Any other sibling
	// closes the card instead of being ignored.
	for key := range top {
		if !frameKeyKnown(b, key) {
			return nil, fetchClosed
		}
	}
	snap, ok := top[b.Interact.Snapshot]
	if !ok || string(bytes.TrimSpace(snap)) == "null" {
		return nil, fetchEmpty
	}
	// The snapshot object is the list wrapper. A repeat of its own keys
	// closes the frame. A repeat inside one item closes only that card.
	if dup, err := duplicateDirectKeys(snap); err == nil && dup {
		return nil, fetchClosed
	}
	var box map[string]json.RawMessage
	if json.Unmarshal(snap, &box) != nil || box == nil {
		if string(bytes.TrimSpace(snap)) == "{}" {
			return nil, fetchEmpty
		}
		return nil, fetchKeep
	}
	items, ok := box[b.Interact.Items]
	if !ok || string(bytes.TrimSpace(items)) == "null" {
		return nil, fetchEmpty
	}
	var arr []json.RawMessage
	if json.Unmarshal(items, &arr) != nil {
		return nil, fetchKeep
	}
	if len(arr) == 0 {
		return nil, fetchEmpty
	}
	return arr, fetchItems
}

// frameKeyKnown is the allowlist of keys that may sit beside each other on
// the first interaction frame. Fixtures and the captured stream use only
// the snapshot name. State arrives on a later frame and is not listed.
func frameKeyKnown(b *adapters.Bundle, key string) bool {
	return b != nil && b.Interact.Snapshot != "" && key == b.Interact.Snapshot
}

func (n *Node) moltenPull(ctx context.Context, cl *rpc.Client, b *adapters.Bundle, conv string) {
	items, kind, _ := n.moltenFetch(ctx, cl, b, conv)
	switch kind {
	case fetchOversize:
		n.moltenOversize(conv)
	case fetchClosed:
		n.moltenClosed(conv)
	case fetchKeep:
		return
	default:
		n.moltenApply(conv, items)
	}
}

func (n *Node) moltenFetch(ctx context.Context, cl *rpc.Client, b *adapters.Bundle, conv string) ([]moltenParsed, fetchKind, error) {
	if cl == nil || b == nil || b.Interact.Session == "" {
		return nil, fetchKeep, errors.New("no catalog")
	}
	var resp json.RawMessage
	err := cl.Call(rpc.WithSession(ctx, conv), rpc.WatchSessionInteractions(), map[string]string{b.Interact.Session: conv}, &resp)
	if errors.Is(err, rpc.ErrSnapshotTooLarge) {
		return nil, fetchOversize, nil
	}
	if err != nil {
		return nil, fetchKeep, err
	}
	arr, kind := splitFrame(b, resp)
	if kind != fetchItems {
		return nil, kind, nil
	}
	items := make([]moltenParsed, len(arr))
	for i, raw := range arr {
		items[i] = parseItem(b, raw, i)
	}
	return items, fetchItems, nil
}

func (n *Node) moltenApply(conv string, items []moltenParsed) {
	t := n.moltenCards()
	if t == nil || !t.use() {
		return
	}
	t.mu.Lock()
	notes := t.applyLocked(conv, items, n.now())
	t.mu.Unlock()
	n.moltenEmit(notes)
}

func (n *Node) moltenOversize(conv string) {
	item := moltenParsed{
		iid: "oversize", digest: "oversize", local: true, headline: moltenReasonSnap,
		view:  moltenView{Kind: kindLocal, LocalOnly: true, Reason: moltenReasonSnap},
		reply: moltenReply{mode: replyNone, kind: kindLocal},
	}
	n.moltenApply(conv, []moltenParsed{item})
}

func (n *Node) moltenClosed(conv string) {
	item := moltenParsed{
		iid: "unrecognized", digest: "unrecognized", local: true, headline: moltenReasonLocal,
		view:  moltenView{Kind: kindLocal, LocalOnly: true, Reason: moltenReasonLocal},
		reply: moltenReply{mode: replyNone, kind: kindLocal},
	}
	n.moltenApply(conv, []moltenParsed{item})
}

func fillCard(c *moltenCard, item moltenParsed, now time.Time) {
	c.iid = item.iid
	c.qid = item.qid
	c.digest = item.digest
	c.view = item.view
	c.view.Card = c.id
	c.ask = stampAsk(item.ask, c.conv, c.id)
	c.reply = item.reply
	c.local = item.local
	c.mcp = item.mcp
	c.kind = item.view.Kind
	c.headline = item.headline
	c.seen = now
}

func (t *moltenTable) applyLocked(conv string, items []moltenParsed, now time.Time) []moltenNote {
	t.expireLocked(now)
	seen := map[string]bool{}
	var fresh []string
	for _, item := range items {
		if item.iid == "" {
			continue
		}
		id := moltenCardID(t.salt[:], conv, item.iid)
		if id == "" {
			continue
		}
		seen[id] = true
		if c := t.by[id]; c != nil && c.conv == conv {
			// A send in flight still has to pick up a newer snapshot, or a
			// digest mismatch would leave the previous command on the page.
			if c.sending {
				fillCard(c, item, now)
				continue
			}
			if c.done && t.buriedLocked(id, now) {
				c.seen = now
				continue
			}
			if c.done {
				c.done = false
				c.sending = false
				c.announced = false
				fresh = append(fresh, id)
			}
			fillCard(c, item, now)
			continue
		}
		if t.buriedLocked(id, now) {
			continue
		}
		card := &moltenCard{conv: conv, id: id}
		fillCard(card, item, now)
		t.by[id] = card
		t.order = append(t.order, id)
		fresh = append(fresh, id)
	}
	var notes []moltenNote
	keep := make([]string, 0, len(t.order))
	for _, id := range t.order {
		c := t.by[id]
		if c == nil {
			continue
		}
		if c.conv == conv && !seen[id] {
			if c.sending {
				keep = append(keep, id)
				continue
			}
			if c.announced && !c.told {
				c.told = true
				notes = append(notes, moltenNote{conv: conv, action: "answered", card: id, text: c.headline, class: noteClass(c)})
			}
			t.dropLocked(id)
			continue
		}
		keep = append(keep, id)
	}
	t.order = keep
	t.evictLocked(&notes)
	for _, id := range fresh {
		c := t.by[id]
		if c == nil || c.announced || c.done || c.sending {
			continue
		}
		c.announced = true
		notes = append(notes, moltenNote{conv: conv, action: "notify", card: id, text: c.headline, class: noteClass(c)})
	}
	return notes
}

func (t *moltenTable) answerableLocked() int {
	n := 0
	for _, id := range t.order {
		c := t.by[id]
		if c != nil && !c.done && !c.sending {
			n++
		}
	}
	return n
}

// evictLocked drops the oldest answerable card until the table is within
// the cap. A card that is done or in the middle of a send stays: dropping
// it would let the same interaction id be built again.
func (t *moltenTable) evictLocked(notes *[]moltenNote) {
	for t.answerableLocked() > moltenCardCap {
		idx := -1
		var id string
		for i, cand := range t.order {
			c := t.by[cand]
			if c != nil && !c.done && !c.sending {
				idx = i
				id = cand
				break
			}
		}
		if idx < 0 {
			return
		}
		t.order = append(t.order[:idx], t.order[idx+1:]...)
		if c := t.by[id]; c != nil && c.announced && !c.told {
			c.told = true
			*notes = append(*notes, moltenNote{conv: c.conv, action: "answered", card: id, text: c.headline, class: noteClass(c)})
		}
		t.dropLocked(id)
	}
}

func (t *moltenTable) tombLocked(id string, now time.Time) {
	if id == "" {
		return
	}
	if t.tombs == nil {
		t.tombs = map[string]time.Time{}
	}
	if now.IsZero() {
		now = time.Now()
	}
	t.tombs[id] = now.Add(moltenCardTTL)
}

func (t *moltenTable) buriedLocked(id string, now time.Time) bool {
	until, ok := t.tombs[id]
	if !ok {
		return false
	}
	if !now.IsZero() && now.After(until) {
		delete(t.tombs, id)
		return false
	}
	return true
}

func stampAsk(ask *CursorAsk, conv, id string) *CursorAsk {
	if ask == nil {
		return nil
	}
	out := *ask
	out.Conversation = conv
	out.ToolCallID = id
	out.Questions = append([]AskQuestion(nil), ask.Questions...)
	return &out
}

func (t *moltenTable) expireLocked(now time.Time) {
	if now.IsZero() {
		return
	}
	for id, until := range t.tombs {
		if now.After(until) {
			delete(t.tombs, id)
		}
	}
	keep := make([]string, 0, len(t.order))
	for _, id := range t.order {
		c := t.by[id]
		if c == nil || now.Sub(c.seen) > moltenCardTTL {
			t.dropLocked(id)
			continue
		}
		keep = append(keep, id)
	}
	t.order = keep
}

func (n *Node) moltenEmit(notes []moltenNote) {
	for _, note := range notes {
		if note.card == "" || note.conv == "" {
			continue
		}
		class := note.class
		if class == "" {
			class = askClass
		}
		n.emitInterrupt(note.conv, interruptEvent{
			Type: eventInterrupt, Class: class, Action: note.action, CardID: note.card, Text: note.text,
		})
	}
}

func (n *Node) moltenPage(conv string) ([]CursorAsk, []moltenView) {
	t := n.moltenCards()
	if t == nil || !t.use() {
		return nil, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expireLocked(n.now())
	var asks []CursorAsk
	var views []moltenView
	for _, id := range t.order {
		c := t.by[id]
		if c == nil || c.conv != conv || c.done {
			continue
		}
		if c.ask != nil && !c.local {
			asks = append(asks, *c.ask)
			continue
		}
		v := c.view
		v.Card = c.id
		v.Fields = append([]moltenField(nil), c.view.Fields...)
		if c.view.Actions != nil {
			v.Actions = append([]string(nil), c.view.Actions...)
		}
		views = append(views, v)
	}
	return asks, views
}

func (n *Node) moltenHasLive(conv string) bool {
	t := n.moltenCards()
	if t == nil || !t.use() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := n.now()
	for _, c := range t.by {
		if c.conv == conv && !c.done && now.Sub(c.seen) <= moltenCardTTL {
			return true
		}
	}
	return false
}

func (n *Node) moltenHasAny(conv string) bool {
	t := n.moltenCards()
	if t == nil || !t.use() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range t.by {
		if c.conv == conv {
			return true
		}
	}
	return false
}

func (n *Node) moltenHasLiveAny() bool {
	t := n.moltenCards()
	if t == nil || !t.use() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := n.now()
	for _, c := range t.by {
		if !c.done && now.Sub(c.seen) <= moltenCardTTL {
			return true
		}
	}
	return false
}

func (n *Node) moltenOwns(id string) bool {
	t := n.moltenCards()
	if t == nil || !t.use() || id == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.by[id]
	return ok
}

type claimState int

const (
	claimMissing claimState = iota
	claimDone
	claimBusy
	claimOK
)

func (n *Node) moltenClaim(id string) (moltenCard, claimState) {
	t := n.moltenCards()
	if t == nil || !t.use() {
		return moltenCard{}, claimMissing
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expireLocked(n.now())
	c := t.by[id]
	if c == nil {
		return moltenCard{}, claimMissing
	}
	if c.done {
		return *c, claimDone
	}
	if c.sending {
		return *c, claimBusy
	}
	c.sending = true
	return *c, claimOK
}

func (n *Node) moltenRelease(id string) {
	t := n.moltenCards()
	if t == nil || !t.use() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if c := t.by[id]; c != nil {
		c.sending = false
	}
}

func (n *Node) moltenTombstone(id string) {
	t := n.moltenCards()
	if t == nil || !t.use() {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := n.now()
	// The tomb outlives the row. Evicting or dropping the row must not make
	// the same id answerable again inside the TTL.
	t.tombLocked(id, now)
	c := t.by[id]
	if c == nil {
		return
	}
	c.done = true
	c.sending = false
	c.seen = now
	if t.gone != nil {
		t.gone(c.conv, id)
	}
}

func (n *Node) moltenRemove(id string) []moltenNote {
	t := n.moltenCards()
	if t == nil || !t.use() {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.by[id]
	if c == nil {
		return nil
	}
	var notes []moltenNote
	if c.announced && !c.told {
		c.told = true
		notes = append(notes, moltenNote{conv: c.conv, action: "answered", card: id, text: c.headline, class: noteClass(c)})
	}
	t.dropLocked(id)
	keep := make([]string, 0, len(t.order))
	for _, cur := range t.order {
		if cur != id {
			keep = append(keep, cur)
		}
	}
	t.order = keep
	return notes
}

func (n *Node) moltenDropUnlisted(known map[string]bool) {
	t := n.moltenCards()
	if t == nil || !t.use() {
		return
	}
	t.mu.Lock()
	var notes []moltenNote
	keep := make([]string, 0, len(t.order))
	for _, id := range t.order {
		c := t.by[id]
		if c == nil {
			continue
		}
		if !known[c.conv] {
			// A send in flight has not been tombstoned yet. Dropping the
			// row here would let the same id be built and answered again.
			if c.sending {
				keep = append(keep, id)
				continue
			}
			if c.announced && !c.done {
				notes = append(notes, moltenNote{conv: c.conv, action: "answered", card: id, text: c.headline, class: noteClass(c)})
			}
			t.dropLocked(id)
			continue
		}
		keep = append(keep, id)
	}
	t.order = keep
	t.mu.Unlock()
	n.moltenEmit(notes)
}

func (n *Node) moltenDropCards() {
	t := n.moltenCards()
	if t == nil || !t.use() {
		return
	}
	t.mu.Lock()
	var notes []moltenNote
	for _, id := range t.order {
		c := t.by[id]
		if c != nil && c.announced && !c.done {
			notes = append(notes, moltenNote{conv: c.conv, action: "answered", card: id, text: c.headline, class: noteClass(c)})
		}
	}
	for id := range t.by {
		t.dropLocked(id)
	}
	t.order = nil
	t.mu.Unlock()
	n.moltenEmit(notes)
}

func (n *Node) moltenRefresh(ctx context.Context, cl *rpc.Client, b *adapters.Bundle, sess map[string]daemonSession) {
	if cl == nil || b == nil || b.Interact.Session == "" || b.Interact.Items == "" {
		return
	}
	known := map[string]bool{}
	var watch []string
	for id, s := range sess {
		if s.hidden {
			continue
		}
		known[id] = true
		if s.gen || s.ask || n.moltenHasAny(id) {
			watch = append(watch, id)
		}
	}
	n.moltenDropUnlisted(known)
	slices.Sort(watch)
	if len(watch) > moltenWatchCap {
		watch = watch[:moltenWatchCap]
	}
	for _, id := range watch {
		if ctx.Err() != nil {
			return
		}
		n.moltenPull(ctx, cl, b, id)
	}
}

type moltenDecision struct {
	ID       string          `json:"id"`
	Card     string          `json:"card"`
	Decision string          `json:"decision"`
	Content  json.RawMessage `json:"content"`
	Agent    string          `json:"agent,omitempty"`
	Token    string          `json:"token,omitempty"`
}

func (n *Node) moltenAnswer(ctx context.Context, c Caller, a moltenDecision) (res any, err error) {
	defer func() { res, err = goneResolved(res, err) }()
	if !validCardID(a.Card) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid card")
	}
	rec, st := n.moltenClaim(a.Card)
	switch st {
	case claimMissing, claimDone:
		return nil, moltenGone()
	case claimBusy:
		return nil, protocol.NewError(protocol.CodeUnavailable, "that card is being answered from another device already")
	}
	committed := false
	defer func() {
		if !committed {
			n.moltenRelease(rec.id)
		}
	}()
	if rec.conv != a.ID {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	once := a.Decision == "approve" || a.Decision == "reject"
	info := moltenAskInfo(&rec)
	if err := n.checkAgentAnswer(ctx, hostCursor, rec.conv, rec.id, info, rec.digest, a.Agent, a.Token, once); err != nil {
		return nil, err
	}
	trace := n.agentTrace(hostCursor, rec.conv, rec.id, info, a.Agent, a.Token)
	if rec.reply.mode == replyAsk || rec.kind == kindAsk {
		return nil, protocol.NewError(protocol.CodeUnauthorized, "unauthorized")
	}
	if rec.local || rec.reply.mode == replyNone || !slices.Contains(rec.view.Actions, a.Decision) {
		return nil, protocol.NewError(protocol.CodeUnsupported, "unsupported")
	}
	b, _ := n.moltenBundle()
	cl, daemonWhy := n.moltenClient()
	if b == nil || cl == nil || b.Interact.Session == "" {
		return nil, moltenWriteError(string(daemonWhy))
	}
	fresh, kind, err := n.moltenFetch(ctx, cl, b, rec.conv)
	if kind == fetchOversize || err != nil || kind == fetchKeep {
		return nil, moltenUnread()
	}
	item, ok := findItem(fresh, rec.iid)
	if kind == fetchEmpty || !ok {
		committed = true
		n.moltenEmit(n.moltenRemove(rec.id))
		return nil, moltenGone()
	}
	if item.digest != rec.digest {
		n.moltenApply(rec.conv, fresh)
		return nil, moltenChanged()
	}
	body, err := moltenBody(b, rec, a)
	if err != nil {
		return nil, err
	}
	sent, err := n.moltenPost(ctx, cl, b, rec, body, c, a.Decision)
	if sent {
		committed = true
	}
	if err != nil {
		return nil, err
	}
	if a.Decision == "reject" || a.Decision == "decline" {
		trace("reject")
	} else {
		trace("allow")
	}
	return map[string]any{"done": true}, nil
}

func findItem(items []moltenParsed, iid string) (moltenParsed, bool) {
	for _, item := range items {
		if item.iid == iid {
			return item, true
		}
	}
	return moltenParsed{}, false
}

func moltenBody(b *adapters.Bundle, rec moltenCard, a moltenDecision) (any, error) {
	in := b.Interact
	switch rec.reply.mode {
	case replyExec:
		if b.Exec.Key == "" || b.Exec.Approved == "" {
			return nil, protocol.NewError(protocol.CodeUnsupported, "unsupported")
		}
		return map[string]any{
			in.Session: rec.conv,
			in.ID:      rec.iid,
			b.Exec.Key: map[string]any{b.Exec.Approved: a.Decision == "approve"},
		}, nil
	case replyForm:
		return formBody(in, rec, a)
	case replyDecision:
		return decisionBody(b, rec, a.Decision)
	default:
		return nil, protocol.NewError(protocol.CodeUnsupported, "unsupported")
	}
}

func formBody(in adapters.Interaction, rec moltenCard, a moltenDecision) (any, error) {
	names := in.Form
	switch a.Decision {
	case "decline":
		return map[string]any{
			in.Session: rec.conv, in.ID: rec.iid,
			names.Key: map[string]any{names.Decline: map[string]any{}},
		}, nil
	case "cancel":
		return map[string]any{
			in.Session: rec.conv, in.ID: rec.iid,
			names.Key: map[string]any{names.Cancel: map[string]any{}},
		}, nil
	case "accept":
		obj, err := validateForm(rec.reply.props, a.Content)
		if err != nil {
			return nil, protocol.NewError(protocol.CodeBadRequest, "invalid")
		}
		encoded, err := json.Marshal(obj)
		if err != nil {
			return nil, protocol.NewError(protocol.CodeBadRequest, "invalid")
		}
		return map[string]any{
			in.Session: rec.conv, in.ID: rec.iid,
			names.Key: map[string]any{names.Accept: map[string]any{names.Content: json.RawMessage(encoded)}},
		}, nil
	default:
		return nil, protocol.NewError(protocol.CodeUnsupported, "unsupported")
	}
}

func validateForm(props []formProp, raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 || len(raw) > moltenFormMax {
		return nil, errors.New("form")
	}
	var probe json.RawMessage
	if json.Unmarshal(raw, &probe) != nil {
		return nil, errors.New("form")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil, errors.New("form")
	}
	obj, ok := v.(map[string]any)
	if !ok || obj == nil {
		return nil, errors.New("form")
	}
	known := make(map[string]formProp, len(props))
	for _, p := range props {
		known[p.name] = p
	}
	for k := range obj {
		if _, ok := known[k]; !ok {
			return nil, errors.New("form")
		}
	}
	for _, p := range props {
		val, ok := obj[p.name]
		if !ok || val == nil {
			if p.required {
				return nil, errors.New("form")
			}
			continue
		}
		if !formValueOK(p, val) {
			return nil, errors.New("form")
		}
	}
	return obj, nil
}

func formValueOK(p formProp, val any) bool {
	switch p.typ {
	case "string":
		s, ok := val.(string)
		if !ok || utf16Units(s) > moltenFieldMax {
			return false
		}
		return len(p.enum) == 0 || slices.Contains(p.enum, s)
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "integer":
		return jsonWhole(val)
	case "number":
		return jsonFinite(val)
	default:
		return false
	}
}

func jsonWhole(val any) bool {
	n, ok := val.(json.Number)
	if !ok {
		return false
	}
	if _, err := n.Int64(); err == nil {
		return true
	}
	f, err := n.Float64()
	return err == nil && f == float64(int64(f)) && !inf(f)
}

func jsonFinite(val any) bool {
	n, ok := val.(json.Number)
	if !ok {
		return false
	}
	f, err := n.Float64()
	return err == nil && !inf(f)
}

func inf(f float64) bool {
	return f > 1e308 || f < -1e308
}

func decisionBody(b *adapters.Bundle, rec moltenCard, decision string) (any, error) {
	in := b.Interact
	if rec.reply.response == "" || in.Response == "" {
		return nil, protocol.NewError(protocol.CodeUnsupported, "unsupported")
	}
	var side map[string]any
	if rec.reply.rejectOnly {
		if decision != "reject" {
			return nil, protocol.NewError(protocol.CodeUnsupported, "unsupported")
		}
		spec, ok := rejectSpec(b, rec.reply.response)
		if !ok {
			return nil, protocol.NewError(protocol.CodeUnsupported, "unsupported")
		}
		side = map[string]any{spec.Rejected: map[string]any{spec.ReasonField: spec.Reason}}
	} else {
		key := in.Approved
		if decision == "reject" {
			key = in.Rejected
		}
		if key == "" {
			return nil, protocol.NewError(protocol.CodeUnsupported, "unsupported")
		}
		side = map[string]any{key: map[string]any{}}
	}
	resp, err := numbered(in, rec, map[string]any{rec.reply.response: side})
	if err != nil {
		return nil, err
	}
	return map[string]any{in.Session: rec.conv, in.ID: rec.iid, in.Response: resp}, nil
}

// numbered puts the query's number into the answer. The daemon refuses an
// answer whose number is not the query's.
func numbered(in adapters.Interaction, rec moltenCard, resp map[string]any) (map[string]any, error) {
	if rec.qid == 0 {
		return resp, nil
	}
	if in.QueryID == "" {
		return nil, protocol.NewError(protocol.CodeUnsupported, "unsupported")
	}
	resp[in.QueryID] = rec.qid
	return resp, nil
}

// The refusals of a card or question answer. Each starts with the word the
// node used alone before.
func moltenGone() error { return errMoltenGone }

var errMoltenGone = protocol.NewError(protocol.CodeUnavailable, "gone: the computer is no longer waiting on this; it was answered or withdrawn there")

// goneResolved turns moltenGone into the answer every host gives a card it
// no longer has: settled there, nothing sent.
func goneResolved(res any, err error) (any, error) {
	if errors.Is(err, errMoltenGone) {
		return resolvedReply(), nil
	}
	return res, err
}

func resolvedReply() map[string]any { return map[string]any{"answered": false, "resolved": true} }

func moltenChanged() error {
	return protocol.NewError(protocol.CodeBadRequest, "changed: this changed on the computer; look at it again before answering")
}

func moltenUnread() error {
	return protocol.NewError(protocol.CodeUnavailable, "unavailable: what waits on the computer could not be read; try again")
}

// moltenStillSame re-reads the interaction after write admission and before
// RespondToInteraction. A different summary is bad_request "changed", and
// the page takes the new snapshot. A card that is gone, or a snapshot that
// cannot be read, is not sent.
func (n *Node) moltenStillSame(ctx context.Context, cl *rpc.Client, b *adapters.Bundle, rec moltenCard) error {
	fresh, kind, err := n.moltenFetch(ctx, cl, b, rec.conv)
	if kind == fetchOversize || err != nil || kind == fetchKeep {
		return moltenUnread()
	}
	item, ok := findItem(fresh, rec.iid)
	if kind == fetchEmpty || !ok {
		n.moltenEmit(n.moltenRemove(rec.id))
		return moltenGone()
	}
	if item.digest != rec.digest {
		n.moltenApply(rec.conv, fresh)
		return moltenChanged()
	}
	return nil
}

func (n *Node) moltenPost(ctx context.Context, cl *rpc.Client, b *adapters.Bundle, rec moltenCard, body any, c Caller, decision string) (bool, error) {
	route, why := n.moltenRoute(ctx, rec.conv)
	if route != routeMolten {
		return false, moltenWriteError(why)
	}
	// Admission sits between the digest check that built body and this Call.
	// Read the card again after the write is allowed. A summary that moved
	// is the same "changed" refusal, and nothing is sent.
	if err := n.moltenStillSame(ctx, cl, b, rec); err != nil {
		return false, err
	}
	var resp json.RawMessage
	err := cl.Call(rpc.WithSession(ctx, rec.conv), rpc.RespondToInteraction(), body, &resp)
	// Tombstone once Call has returned or the write may already have left
	// the machine. A refusal before that releases the claim.
	stuck := moltenCallStuck(err)
	accepted := err == nil && moltenAccepted(b, resp)
	if stuck || err == nil {
		n.moltenTombstone(rec.id)
	}
	result := "accepted"
	if stuck {
		result = "transport"
	} else if err != nil {
		result = "unavailable"
	} else if !accepted {
		result = "gone"
	}
	if n.log != nil {
		n.log.Info("cursor interaction answered", "kind", rec.kind, "conversation", rec.conv, "decision", decision, "result", result, "device", c.Device)
	}
	if stuck {
		return true, protocol.NewError(protocol.CodeUnavailable, "the daemon did not answer and the answer may have gone out; it was not sent again")
	}
	if err != nil {
		return false, protocol.NewError(protocol.CodeUnavailable, "unavailable: the answer did not reach the computer; try again")
	}
	if !accepted {
		return true, moltenGone()
	}
	if note, ok := n.moltenMarkTold(rec.id); ok {
		n.moltenEmit([]moltenNote{note})
	}
	return true, nil
}

// moltenMarkTold records that the phone has been told this card is answered.
// A later snapshot drop does not say it again. A card that was never
// announced, or was already told, returns false.
func (n *Node) moltenMarkTold(id string) (moltenNote, bool) {
	t := n.moltenCards()
	if t == nil || !t.use() || id == "" {
		return moltenNote{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.by[id]
	if c == nil || !c.announced || c.told {
		return moltenNote{}, false
	}
	c.told = true
	return moltenNote{conv: c.conv, action: "answered", card: id, text: c.headline, class: noteClass(c)}, true
}

// moltenCallStuck is true when the respond may already have been written.
// Errors raised before the request leaves the machine are not stuck.
func moltenCallStuck(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, rpc.ErrAnswerTooLarge) || errors.Is(err, rpc.ErrTransport) || errors.Is(err, rpc.ErrDecode) {
		return true
	}
	var de *rpc.Error
	return errors.As(err, &de)
}

func moltenAccepted(b *adapters.Bundle, raw json.RawMessage) bool {
	if b == nil || b.Enums.InteractionAccepted == "" {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	return rawText(fields[b.Interact.Status]) == b.Enums.InteractionAccepted
}

func (n *Node) moltenBuried(id string) bool {
	t := n.moltenCards()
	if t == nil || !t.use() || id == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buriedLocked(id, n.now())
}

func (n *Node) moltenAskAnswer(ctx context.Context, c Caller, conv, card string, answers map[string][]string, other map[string]string, skip bool, agent, token string) (handled bool, res any, err error) {
	defer func() { res, err = goneResolved(res, err) }()
	if !n.moltenOwns(card) {
		// The row can leave after a successful answer. The tomb still owns
		// the id, so a second answer must not fall through to another path.
		if n.moltenBuried(card) {
			return true, nil, moltenGone()
		}
		return false, nil, nil
	}
	rec, st := n.moltenClaim(card)
	switch st {
	case claimMissing:
		return false, nil, nil
	case claimDone:
		return true, nil, moltenGone()
	case claimBusy:
		return true, nil, protocol.NewError(protocol.CodeUnavailable, "that question is being answered from another device already")
	}
	committed := false
	defer func() {
		if !committed {
			n.moltenRelease(rec.id)
		}
	}()
	route, why := n.moltenRoute(ctx, conv)
	if route != routeMolten {
		return true, nil, moltenWriteError(why)
	}
	if rec.conv != conv {
		return true, nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	info := moltenAskInfo(&rec)
	if err := n.checkAgentAnswer(ctx, hostCursor, rec.conv, rec.id, info, rec.digest, agent, token, true); err != nil {
		return true, nil, err
	}
	trace := n.agentTrace(hostCursor, rec.conv, rec.id, info, agent, token)
	if rec.reply.mode != replyAsk {
		return true, nil, protocol.NewError(protocol.CodeUnauthorized, "unauthorized")
	}
	if rec.local || rec.ask == nil {
		return true, nil, protocol.NewError(protocol.CodeUnsupported, "unsupported")
	}
	if !answersFit(rec.ask, answers, other, skip) {
		return true, nil, protocol.NewError(protocol.CodeBadRequest, "invalid answer")
	}
	b, _ := n.moltenBundle()
	cl, daemonWhy := n.moltenClient()
	if b == nil || cl == nil {
		return true, nil, moltenWriteError(string(daemonWhy))
	}
	fresh, kind, err := n.moltenFetch(ctx, cl, b, rec.conv)
	if kind == fetchOversize || err != nil || kind == fetchKeep {
		return true, nil, moltenUnread()
	}
	item, ok := findItem(fresh, rec.iid)
	if kind == fetchEmpty || !ok {
		committed = true
		n.moltenEmit(n.moltenRemove(rec.id))
		return true, nil, moltenGone()
	}
	if item.digest != rec.digest {
		n.moltenApply(rec.conv, fresh)
		return true, nil, moltenChanged()
	}
	body, err := askBody(b, rec, answers, other, skip)
	if err != nil {
		return true, nil, err
	}
	sent, err := n.moltenPost(ctx, cl, b, rec, body, c, map[bool]string{true: "skip", false: "answer"}[skip])
	if sent {
		committed = true
	}
	if err != nil {
		return true, nil, err
	}
	if skip {
		trace("skip")
	} else {
		trace("answer")
	}
	if n.log != nil {
		n.log.Info("cursor question answered", "conversation", conv, "device", c.Device, "skipped", skip)
	}
	n.rememberMoltenAnswer(conv, card, rec.ask, moltenAnswerArgs{Answers: answers, Other: other, Skip: skip})
	if skip {
		return true, map[string]bool{"skipped": true}, nil
	}
	return true, map[string]bool{"answered": true}, nil
}

func answersFit(ask *CursorAsk, answers map[string][]string, other map[string]string, skip bool) bool {
	if skip {
		return true
	}
	if ask == nil {
		return false
	}
	seen := map[string]bool{}
	for _, q := range ask.Questions {
		ids := answers[q.ID]
		text := other[q.ID]
		if len(ids) == 0 && text == "" {
			return false
		}
		if !q.AllowMultiple && len(ids) > 1 {
			return false
		}
		known := map[string]bool{}
		for _, opt := range q.Options {
			known[opt.ID] = true
		}
		for _, id := range ids {
			if !known[id] {
				return false
			}
		}
		seen[q.ID] = true
	}
	for id := range answers {
		if !seen[id] {
			return false
		}
	}
	for id := range other {
		if !seen[id] {
			return false
		}
	}
	return true
}

func askBody(b *adapters.Bundle, rec moltenCard, answers map[string][]string, other map[string]string, skip bool) (any, error) {
	in := b.Interact
	a := in.Ask
	if in.Response == "" || a.Response == "" || a.Result == "" {
		return nil, protocol.NewError(protocol.CodeUnsupported, "unsupported")
	}
	result := map[string]any{}
	if skip {
		if a.Skip == "" || a.SkipReason == "" || a.Skipped == "" {
			return nil, protocol.NewError(protocol.CodeUnsupported, "unsupported")
		}
		result[a.Skip] = map[string]any{a.SkipReason: a.Skipped}
	} else {
		if a.Success == "" || a.Answers == "" || a.QuestionID == "" || a.Selected == "" || a.Other == "" {
			return nil, protocol.NewError(protocol.CodeUnsupported, "unsupported")
		}
		list := make([]any, 0, len(rec.ask.Questions))
		for _, q := range rec.ask.Questions {
			ids := answers[q.ID]
			if ids == nil {
				ids = []string{}
			}
			item := map[string]any{a.QuestionID: q.ID, a.Selected: ids}
			if text := other[q.ID]; text != "" {
				item[a.Other] = text
			}
			list = append(list, item)
		}
		result[a.Success] = map[string]any{a.Answers: list}
	}
	resp, err := numbered(in, rec, map[string]any{a.Response: map[string]any{a.Result: result}})
	if err != nil {
		return nil, err
	}
	return map[string]any{in.Session: rec.conv, in.ID: rec.iid, in.Response: resp}, nil
}
