package capability

import "testing"

func TestConfirmActionsDefaults(t *testing.T) {
	d := DefaultSet()
	for _, a := range []Action{ConfirmList, ConfirmRead, NoticeList, NoticeRead, PushConfig, PushSubscribe, PushUnsubscribe} {
		if !Known(a) || !d[a] {
			t.Errorf("%s must be known and granted by default", a)
		}
	}
	if !Known(ConfirmAnswer) || d[ConfirmAnswer] {
		t.Fatal("confirm.answer must be known and off by default")
	}
	if Known("confirm.submit") || Known("confirm.get") || Known("confirm.withdraw") || Known("notice.submit") {
		t.Fatal("the local-only confirm and notice actions are not grantable")
	}
}
