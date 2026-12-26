package db

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestSplitPrompt(t *testing.T) {
	notice := "<timestamp>Friday, Nov 6, 2026, 6:36 PM (UTC+8)</timestamp>\n<system_notification>\nThe following task has finished.\n<task>\nkind: shell\n</task>\n</system_notification>\n<user_query>Briefly inform the user about the task result.</user_query>"
	for _, c := range []struct {
		name, in, typed string
		context         []string // substrings the context holds
		noContext       []string // substrings it must not hold
	}{
		{name: "plain", in: "继续", typed: "继续"},
		{name: "plain keeps its spacing", in: "  a\n\n\n\nb  ", typed: "  a\n\n\n\nb  "},
		{name: "a background notice is all context", in: notice, typed: "",
			context: []string{"Friday, Nov 6", "The following task has finished.", "kind: shell", "Briefly inform the user"}},
		{name: "text typed after a notice", in: notice + "\n\n1. fold this\n2. fix the page", typed: "1. fold this\n2. fix the page",
			context: []string{"Briefly inform the user"}},
		{name: "a query with a timestamp", in: "<timestamp>Friday</timestamp>\n<user_query>\nopen the file\n</user_query>", typed: "open the file",
			context: []string{"Friday"}, noContext: []string{"open the file"}},
		{name: "a query alone is unwrapped", in: "<user_query>hello</user_query>", typed: "hello"},
		{name: "unknown tags stay", in: "see <b>this</b> <timestamp>x</timestamp>", typed: "see <b>this</b>", context: []string{"x"}},
		{name: "an unclosed block stays", in: "<timestamp>no end", typed: "<timestamp>no end"},
	} {
		t.Run(c.name, func(t *testing.T) {
			typed, ctx := splitPrompt(c.in)
			if typed != c.typed {
				t.Fatalf("typed %q, want %q", typed, c.typed)
			}
			if len(c.context) == 0 && ctx != "" {
				t.Fatalf("unexpected context %q", ctx)
			}
			for _, s := range c.context {
				if !strings.Contains(ctx, s) {
					t.Fatalf("context %q lacks %q", ctx, s)
				}
			}
			for _, s := range c.noContext {
				if strings.Contains(ctx, s) {
					t.Fatalf("context %q holds %q", ctx, s)
				}
			}
			if strings.Contains(typed+ctx, "<timestamp>") && c.name != "an unclosed block stays" {
				t.Fatalf("a tag is left: %q / %q", typed, ctx)
			}
		})
	}
}

func TestReadSplitsUserContext(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 2, false)
	f.user(t, "c1", "b1", "<timestamp>Friday</timestamp>\n<system_notification>synthetic notice</system_notification>\n<user_query>synthetic auto query</user_query>\nsynthetic typed", base)
	f.assistant(t, "c1", "b2", "<timestamp>stays</timestamp>", base)
	r := openReader(t, f.path)
	page, err := r.Read(context.Background(), "c1", ReadOptions{})
	if err != nil || len(page.Bubbles) != 2 {
		t.Fatalf("read: %+v, %v", page, err)
	}
	u, a := page.Bubbles[0], page.Bubbles[1]
	if u.Text != "synthetic typed" || !strings.Contains(u.Context, "synthetic notice") || !strings.Contains(u.Context, "synthetic auto query") {
		t.Fatalf("user bubble: %+v", u)
	}
	if a.Text != "<timestamp>stays</timestamp>" || a.Context != "" {
		t.Fatalf("an assistant bubble is not split: %+v", a)
	}
}

func TestTakeAnswers(t *testing.T) {
	reply := "<send_user_message_question_reply>\n[{\"questionItemId\":\"[\\\"request_user_input_async\\\",\\\"call_synthetic\\\",0]\",\"question\":\"Synthetic: turn the switch off and on?\",\"answer\":\"Synthetic: done\"}]\n</send_user_message_question_reply>"
	for _, c := range []struct {
		name, in, typed string
		answers         []Answer
	}{
		{name: "a reply and a message", in: reply + "\n\nsynthetic follow-up", typed: "synthetic follow-up",
			answers: []Answer{{Question: "Synthetic: turn the switch off and on?", Answer: "Synthetic: done"}}},
		{name: "a reply alone", in: reply, typed: "",
			answers: []Answer{{Question: "Synthetic: turn the switch off and on?", Answer: "Synthetic: done"}}},
		{name: "several choices", in: `<send_user_message_question_reply>[{"question":"Synthetic extras?","answer":["Cache","Auth"]},{"question":"Synthetic db?","answer":"SQLite"}]</send_user_message_question_reply>`,
			answers: []Answer{{Question: "Synthetic extras?", Answer: "Cache、Auth"}, {Question: "Synthetic db?", Answer: "SQLite"}}},
		{name: "not a reply list stays", in: "<send_user_message_question_reply>not json</send_user_message_question_reply> x", typed: "<send_user_message_question_reply>not json</send_user_message_question_reply> x"},
		{name: "an unclosed reply stays", in: "<send_user_message_question_reply>[", typed: "<send_user_message_question_reply>["},
		{name: "no reply", in: "继续", typed: "继续"},
	} {
		t.Run(c.name, func(t *testing.T) {
			typed, got := takeAnswers(c.in)
			if typed != c.typed || !reflect.DeepEqual(got, c.answers) {
				t.Fatalf("got %q %+v, want %q %+v", typed, got, c.typed, c.answers)
			}
		})
	}
	many := "<send_user_message_question_reply>[" + strings.TrimSuffix(strings.Repeat(`{"question":"q","answer":"a"},`, 20), ",") + "]</send_user_message_question_reply>"
	if _, got := takeAnswers(many); len(got) != maxAnswers {
		t.Fatalf("%d answers kept, want %d", len(got), maxAnswers)
	}
}

func TestReadLiftsAnswers(t *testing.T) {
	f := newFixture(t)
	f.composer(t, "c1", "One", "", 1_000, "completed", 1, false)
	f.user(t, "c1", "b1", "<user_query><send_user_message_question_reply>[{\"question\":\"Synthetic q?\",\"answer\":\"Synthetic a\"}]</send_user_message_question_reply>\n\nsynthetic typed</user_query>", base)
	r := openReader(t, f.path)
	page, err := r.Read(context.Background(), "c1", ReadOptions{})
	if err != nil || len(page.Bubbles) != 1 {
		t.Fatalf("read %+v, %v", page, err)
	}
	b := page.Bubbles[0]
	if b.Text != "synthetic typed" || !reflect.DeepEqual(b.Answers, []Answer{{Question: "Synthetic q?", Answer: "Synthetic a"}}) {
		t.Fatalf("bubble %+v", b)
	}
}
