package node

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/featureop"
	"github.com/Miks221/tether-public/internal/cursor/patchfile"
)

const featureTokenRel = "molten/dist/engine/token.cjs"

func featureTokenBody() []byte { return []byte("token-original-v1\n") }

func tokenFeature(sum string) adapters.Feature {
	return adapters.Feature{
		Name:  "token-deliver",
		Files: []string{featureTokenRel},
		Builds: map[string]map[string]string{
			"3.32.24": {featureTokenRel: sum},
			"3.32.25": {featureTokenRel: sum},
		},
		Anchor: func(string, []byte) int { return 1 },
		Transform: func(rel string, original []byte) ([]byte, error) {
			return append(append([]byte{}, original...), []byte("/*token*/\n")...), nil
		},
	}
}

// startTwoFeatureNode is startFeatureNode with token-deliver in the
// catalog too, on a file of its own.
func startTwoFeatureNode(t *testing.T, script *signScript) (*Node, *fakeCursor, string, string) {
	t.Helper()
	n, cur, bundle, app := startFeatureNode(t, script.Run)
	token := filepath.Join(app, filepath.FromSlash(featureTokenRel))
	if err := os.WriteFile(token, featureTokenBody(), 0o644); err != nil {
		t.Fatal(err)
	}
	setFeatureCatalog(n, moltenFeature(), tokenFeature(featureSum(featureTokenBody())))
	saveIdentity(t, n, fixtureIdentity, nil)
	return n, cur, bundle, app
}

func setFeatureCatalog(n *Node, feats ...adapters.Feature) {
	rt := n.frt()
	rt.mu.Lock()
	rt.hooks.catalog = func(string) []adapters.Feature { return append([]adapters.Feature{}, feats...) }
	rt.mu.Unlock()
}

func featureCallAnswer(t *testing.T, n *Node, args string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		res, err := call(t, n, "cursor.patch.feature", args)
		if err == nil {
			ans, _ := res.(map[string]any)
			return ans
		}
		if !strings.Contains(err.Error(), "busy") || time.Now().After(deadline) {
			t.Fatalf("%s: %v", args, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func loadSwitch(t *testing.T, n *Node) patchfile.File {
	t.Helper()
	f, err := patchfile.Load(n.cfg.CursorPatchPath())
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// restartWhileLocked turns a feature on or off with a restart, while
// another write takes the install lock right after the restart. It returns
// that lock: the restart is noted and nothing is settled yet.
func restartWhileLocked(t *testing.T, n *Node, args string) *featureop.Lock {
	t.Helper()
	var held *featureop.Lock
	rt := n.frt()
	rt.mu.Lock()
	rt.hooks.afterRestart = func() {
		lk, err := featureop.LockInstall(context.Background(), n.cursorAppDir(), n.cfg.Paths.State)
		if err != nil {
			t.Error(err)
			return
		}
		held = lk
	}
	rt.mu.Unlock()
	t.Cleanup(func() {
		rt.mu.Lock()
		rt.hooks.afterRestart = nil
		rt.mu.Unlock()
	})
	if ans := featureCallAnswer(t, n, args); ans["restarted"] != true {
		t.Fatalf("answer %v", ans)
	}
	if held == nil {
		t.Fatal("lock was not taken after the restart")
	}
	rt.mu.Lock()
	rt.hooks.afterRestart = nil
	rt.mu.Unlock()
	return held
}

// A restart loads every feature the write left pending-restart, not only
// the one the call named: both end applied, and after one is turned off
// with a restart the one left on is applied.
func TestFeatureRestartSettlesEveryLoadedFeature(t *testing.T) {
	script := &signScript{matches: 1}
	n, cur, _, _ := startTwoFeatureNode(t, script)
	featureCallAnswer(t, n, `{"name":"molten-login","on":true}`)
	if f := loadSwitch(t, n); f.Status["molten-login"] != adapters.FeaturePendingRestart {
		t.Fatalf("before the restart: %+v", f)
	}
	featureCallAnswer(t, n, `{"name":"token-deliver","on":true,"restart":true}`)
	f := loadSwitch(t, n)
	if !f.Has("molten-login") || !f.Has("token-deliver") ||
		f.Status["molten-login"] != adapters.FeatureApplied || f.Status["token-deliver"] != adapters.FeatureApplied {
		t.Fatalf("after on with restart: %+v", f)
	}
	featureCallAnswer(t, n, `{"name":"molten-login","on":false,"restart":true}`)
	f = loadSwitch(t, n)
	if f.Has("molten-login") || !f.Has("token-deliver") || f.Status["token-deliver"] != adapters.FeatureApplied {
		t.Fatalf("after off with restart: %+v", f)
	}
	cur.mu.Lock()
	restarts := cur.restarts
	cur.mu.Unlock()
	if restarts != 2 {
		t.Fatalf("restarts %d", restarts)
	}
}

// cursor.patch apply saves the statuses its own report gives: a feature
// written into the package is pending-restart, one the preview left out is
// unsupported, and the owner's list is kept as it is.
func TestApplyCommitStoresReportedStatuses(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, _, _ := startTwoFeatureNode(t, script)
	featureCallAnswer(t, n, `{"name":"molten-login","on":true}`)
	featureCallAnswer(t, n, `{"name":"token-deliver","on":true}`)
	f := loadSwitch(t, n)
	f.Status["molten-login"] = adapters.FeatureApplied
	f.Status["token-deliver"] = adapters.FeatureApplied
	if err := patchfile.Save(n.cfg.CursorPatchPath(), f); err != nil {
		t.Fatal(err)
	}
	setFeatureCatalog(n, moltenFeature(), tokenFeature(featureSum([]byte("another build\n"))))
	if _, err := call(t, n, "cursor.patch", `{"op":"apply"}`); err != nil {
		t.Fatal(err)
	}
	f = loadSwitch(t, n)
	if !f.Has("molten-login") || !f.Has("token-deliver") || !f.Resigned {
		t.Fatalf("list or resign changed: %+v", f)
	}
	if f.Status["molten-login"] != adapters.FeaturePendingRestart {
		t.Fatalf("written feature: %+v", f.Status)
	}
	if f.Status["token-deliver"] != adapters.FeatureUnsupported {
		t.Fatalf("feature the preview left out: %+v", f.Status)
	}
}

// checkAdapter settles nothing while a snapshot cannot be put back: the
// pending-restart a restart loaded stays until the recovery succeeds.
func TestCheckAdapterSettlesNothingWhenRecoveryFails(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, _ := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	held := restartWhileLocked(t, n, `{"name":"molten-login","on":true,"restart":true}`)
	if _, err := featureop.Take(bundle, n.cfg.Paths.State, n.featureSides()...); err != nil {
		held.Release()
		t.Fatal(err)
	}
	snaps := snapshotsBeside(t, n, bundle)
	if len(snaps) != 1 {
		held.Release()
		t.Fatalf("snapshots %v", snaps)
	}
	sides := filepath.Join(snaps[0], "tether-snap-sides")
	if _, err := os.Stat(sides); err != nil {
		held.Release()
		t.Fatal(err)
	}
	if err := os.Chmod(sides, 0); err != nil {
		held.Release()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sides, 0o600) })
	held.Release()
	n.checkAdapter()
	if f := loadSwitch(t, n); f.Status["molten-login"] != adapters.FeaturePendingRestart {
		t.Fatalf("settled past a failed recovery: %+v", f)
	}
	if err := os.Chmod(sides, 0o600); err != nil {
		t.Fatal(err)
	}
	n.checkAdapter()
	if f := loadSwitch(t, n); f.Status["molten-login"] != adapters.FeatureApplied {
		t.Fatalf("after the recovery: %+v", f)
	}
	if left := snapshotsBeside(t, n, bundle); len(left) != 0 {
		t.Fatalf("snapshots left: %v", left)
	}
}

// A restart note is kept while bridge.key cannot be read and while the
// applied status cannot be saved; the holder after that saves it.
func TestRestartNoteWaitsForReadableKeyAndSave(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, _, _ := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	held := restartWhileLocked(t, n, `{"name":"molten-login","on":true,"restart":true}`)
	key := n.cfg.BridgeKeyPath()
	if err := os.Chmod(key, 0); err != nil {
		held.Release()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(key, 0o600) })
	held.Release()
	n.checkAdapter()
	if f := loadSwitch(t, n); f.Status["molten-login"] != adapters.FeaturePendingRestart {
		t.Fatalf("settled without reading bridge.key: %+v", f)
	}
	if err := os.Chmod(key, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(n.cfg.CursorPatchPath())
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	n.checkAdapter()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if f := loadSwitch(t, n); f.Status["molten-login"] != adapters.FeaturePendingRestart {
		t.Fatalf("status with the save refused: %+v", f)
	}
	n.checkAdapter()
	if f := loadSwitch(t, n); f.Status["molten-login"] != adapters.FeatureApplied {
		t.Fatalf("after the save works again: %+v", f)
	}
}

// A write that stopped with product.json missing left a snapshot. apply
// puts it back before it reads product.json, and then succeeds.
func TestApplyRecoversBeforeReadingProductJSON(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	if _, err := featureop.Take(bundle, n.cfg.Paths.State, n.featureSides()...); err != nil {
		t.Fatal(err)
	}
	product := filepath.Join(app, "product.json")
	if err := os.Remove(product); err != nil {
		t.Fatal(err)
	}
	n.patchMu.Lock()
	n.checkAdapter()
	n.patchMu.Unlock()
	if _, err := os.Stat(product); !os.IsNotExist(err) {
		t.Fatalf("checkAdapter recovered while patchMu was held: %v", err)
	}
	if _, err := call(t, n, "cursor.patch", `{"op":"apply"}`); err != nil {
		t.Fatalf("apply after the crash: %v", err)
	}
	if _, err := os.Stat(product); err != nil {
		t.Fatalf("product.json not restored: %v", err)
	}
	if left := snapshotsBeside(t, n, bundle); len(left) != 0 {
		t.Fatalf("snapshots left: %v", left)
	}
}

// The switch read before the lock says the reapply for this version is
// done, but a snapshot is left: the reapply that saved it stopped before
// its committed marker. featureAfterCheck recovers first and reapplies.
func TestAutoReapplyRecoversBeforeSkipping(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	// The crash is laid down with patchMu held, as no live write runs
	// beside a crashed one: the node's own check after the version bump
	// waits instead of writing under it.
	n.patchMu.Lock()
	saveIdentity(t, n, fixtureIdentity, []string{"molten-login"})
	bumpCursorVersion(t, app)
	_, version, _ := n.adapterInstaller()
	before := loadSwitch(t, n)
	if before.AutoVersion == version {
		n.patchMu.Unlock()
		t.Fatalf("switch already reapplied: %+v", before)
	}
	done := before.Clone()
	done.AutoVersion = version
	done.AutoAttempt = version
	done.Status = map[string]string{"molten-login": adapters.FeaturePendingRestart}
	crashAfterCommit(t, n, bundle, app, string(featureEngineBody())+"/*fixture*/\n", done)
	script.mu.Lock()
	signs := script.signed
	script.mu.Unlock()
	n.patchMu.Unlock()
	n.featureAfterCheck(version, adapters.Report{Status: "cursor-updated", Version: version})
	n.patchMu.Lock()
	n.patchMu.Unlock()
	if left := snapshotsBeside(t, n, bundle); len(left) != 0 {
		t.Fatalf("snapshots left: %v", left)
	}
	script.mu.Lock()
	signed := script.signed
	script.mu.Unlock()
	if signed == signs {
		t.Fatal("reapply skipped on the switch read before recovery")
	}
	f := loadSwitch(t, n)
	if f.AutoVersion != version || !f.Has("molten-login") || f.Status["molten-login"] != adapters.FeaturePendingRestart {
		t.Fatalf("switch %+v", f)
	}
	if !strings.Contains(engineNow(t, app), "/*fixture*/") {
		t.Fatalf("package %q", engineNow(t, app))
	}
}
