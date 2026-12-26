package moltendb_test

import (
	"bytes"
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/moltendb"
	mt "github.com/Miks221/tether-public/internal/cursor/moltendb/moltentest"
)

func TestDecodeTurnShapes(t *testing.T) {
	sp := mt.Cursor33225()
	f := sp.Turn
	user := mt.ID([]byte("u"))
	turn, err := moltendb.DecodeTurn(f, mt.AgentBlock(f, user, []byte("s1"), []byte("s2"), []byte("s3")), 2)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Kind != moltendb.TurnAgent || !bytes.Equal(turn.User, user) || len(turn.Steps) != 2 || turn.MoreSteps != 1 || turn.Gap != 0 || string(turn.Steps[0]) != "s2" || string(turn.Steps[1]) != "s3" {
		t.Fatalf("agent turn: %+v", turn)
	}
	// a long turn keeps its first steps and its last ones, where its answer is
	var steps [][]byte
	for i := 1; i <= 20; i++ {
		steps = append(steps, []byte{'s', byte('a' + i - 1)})
	}
	turn, err = moltendb.DecodeTurn(f, mt.AgentBlock(f, user, steps...), 8)
	if err != nil {
		t.Fatal(err)
	}
	var got string
	for _, s := range turn.Steps {
		got += string(s[1:])
	}
	if got != "abopqrst" || turn.Gap != 2 || turn.MoreSteps != 12 {
		t.Fatalf("long turn: steps %q gap %d more %d", got, turn.Gap, turn.MoreSteps)
	}
	cmd := mt.ID([]byte("ls"))
	turn, err = moltendb.DecodeTurn(f, mt.ShellBlock(sp, cmd, mt.ID([]byte("out"))), 2)
	if err != nil || turn.Kind != moltendb.TurnShell || !bytes.Equal(turn.Command, cmd) {
		t.Fatalf("shell turn: %+v %v", turn, err)
	}

	// over the field count
	var many []byte
	for range 5000 {
		many = protowire.AppendTag(many, 99, protowire.VarintType)
		many = protowire.AppendVarint(many, 1)
	}
	if _, err := moltendb.DecodeTurn(f, append(many, mt.ShellBlock(sp, cmd, nil)...), 2); err == nil {
		t.Fatal("decoded past the field limit")
	}
	// groups, truncated values, an unknown kind, nothing
	var group []byte
	group = protowire.AppendTag(group, 7, protowire.StartGroupType)
	group = protowire.AppendTag(group, 7, protowire.EndGroupType)
	trunc := mt.ShellBlock(sp, cmd, nil)
	unknown := protowire.AppendBytes(protowire.AppendTag(nil, 77, protowire.BytesType), []byte("x"))
	for name, b := range map[string][]byte{"group": group, "truncated": trunc[:len(trunc)-2], "unknown": unknown, "empty": nil} {
		if _, err := moltendb.DecodeTurn(f, b, 2); err == nil {
			t.Fatalf("%s: decoded", name)
		}
	}
}

func FuzzDecodeTurn(fz *testing.F) {
	sp := mt.Cursor33225()
	l := sp.Layout
	f := l.Turn
	fz.Add(mt.AgentBlock(f, mt.ID([]byte("u")), mt.ID([]byte("s")), mt.StepBlock(sp, mt.Say("hi"))))
	fz.Add(mt.ShellBlock(sp, mt.CommandBlock(f, "make\nrm"), nil))
	fz.Add([]byte{0xff, 0xff, 0xff, 0xff, 0x0f})
	fz.Add(protowire.AppendTag(nil, protowire.Number(f.Agent), protowire.StartGroupType))
	fz.Add(mt.StepBlock(sp, mt.ShellCall("run it", "go test ./...\nrm -rf /", "output")))
	fz.Add(mt.StepBlock(sp, mt.EditCall("/x", "body")))
	fz.Add(mt.StepBlock(sp, mt.Think("thought")))
	fz.Add(mt.UserBlock(sp, mt.Msg{ID: "u1", Text: "<user_query>hey</user_query><attached_files>x</attached_files>", At: mt.UserAt}, nil))
	fz.Fuzz(func(t *testing.T, b []byte) {
		turn, err := moltendb.DecodeTurn(f, b, 8)
		if err == nil {
			if turn.Kind == moltendb.TurnUnknown {
				t.Fatal("no kind but no error")
			}
			if len(turn.Steps) > 8 {
				t.Fatalf("%d steps kept", len(turn.Steps))
			}
			for _, v := range append([][]byte{turn.User, turn.Command}, turn.Steps...) {
				if len(v) > len(b) {
					t.Fatal("a value longer than its block")
				}
			}
		}
		lines := append(moltendb.StepLines(l, b), moltendb.UserLines(l, b)...)
		if c, ok := moltendb.CommandText(l, b); ok && (!utf8.ValidString(c) || len(c) > len(b)) {
			t.Fatalf("command of %d bytes", len(c))
		}
		for _, line := range lines {
			switch line.Role {
			case "user", "assistant", "tool":
			default:
				t.Fatalf("role %q", line.Role)
			}
			if len(line.Text) > db.MaxBubbleText || !utf8.ValidString(line.Text) {
				t.Fatalf("line text: %d bytes", len(line.Text))
			}
			if line.Tool != nil && (utf8.RuneCountInString(line.Tool.Summary) > 160 || !utf8.ValidString(line.Tool.Summary)) {
				t.Fatalf("summary of %d runes", utf8.RuneCountInString(line.Tool.Summary))
			}
		}
	})
}
