package featureop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_23_12"
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24"
)

func TestTakeRestoreSymlinkFramework(t *testing.T) {
	bundle := demoBundle(t)
	tool := frameworkTool(bundle)
	if err := os.Chmod(tool, 0o755); err != nil {
		t.Fatal(err)
	}
	lib := frameworkLib(bundle)
	if err := os.Chmod(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	snap, err := Take(bundle, "")
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(bundle)
	rel, err := filepath.Rel(parent, snap.dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Fatalf("snapshot %s is not beside the bundle", snap.dir)
	}
	if !strings.HasPrefix(filepath.Base(snap.dir), ".tether-bundle-snap-") {
		t.Fatalf("snapshot name %s", filepath.Base(snap.dir))
	}
	info, err := os.Lstat(snap.dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("snapshot mode %o", info.Mode())
	}
	if !sameDevice(bundle, snap.dir) {
		t.Fatal("snapshot is on a different volume")
	}
	assertFrameworkLinks(t, snap.tree)
	mutateFramework(t, bundle)
	if err := snap.Restore(); err != nil {
		t.Fatal(err)
	}
	assertFrameworkRestored(t, bundle)
	assertNoSnap(t, parent)
	if _, err := os.Lstat(snap.dir); !os.IsNotExist(err) {
		t.Fatal("snapshot directory was kept")
	}
}

func TestCopyTreePreservesSymlink(t *testing.T) {
	bundle := demoBundle(t)
	if err := os.Chmod(frameworkTool(bundle), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(frameworkLib(bundle), 0o755); err != nil {
		t.Fatal(err)
	}
	container := t.TempDir()
	tree := filepath.Join(container, "bundle")
	if err := copyTree(bundle, tree); err != nil {
		t.Fatal(err)
	}
	assertFrameworkLinks(t, tree)
	info, err := os.Lstat(filepath.Join(tree, "Contents", "MacOS", "tool"))
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("copied mode %v %v", info, err)
	}
	mutateFramework(t, bundle)
	snap := &Snap{root: bundle, dir: container, tree: tree}
	if err := snap.Restore(); err != nil {
		t.Fatal(err)
	}
	assertFrameworkRestored(t, bundle)
}

func TestClonefileKeepsSymlink(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("clonefile is darwin")
	}
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a"), []byte("a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(src, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "clone")
	if err := cloneFile(src, dst); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(filepath.Join(dst, "link"))
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("clonefile did not keep the symlink")
	}
	if got, err := os.Readlink(filepath.Join(dst, "link")); err != nil || got != "a" {
		t.Fatalf("link %q %v", got, err)
	}
	info, err := os.Lstat(filepath.Join(dst, "a"))
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("cloned mode %v %v", info, err)
	}
}

func TestTakeRejectsEscapingSymlink(t *testing.T) {
	t.Run("absolute", func(t *testing.T) {
		parent := t.TempDir()
		bundle := filepath.Join(parent, "Fixture.app")
		tool := frameworkTool(bundle)
		writeFile(t, tool, "tool-v1")
		if err := os.Symlink(filepath.Join(t.TempDir(), "outside"), filepath.Join(bundle, "Contents", "abs")); err != nil {
			t.Fatal(err)
		}
		_, err := Take(bundle, "")
		if !errors.Is(err, errLinkEscape) {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(tool)
		if err != nil || string(raw) != "tool-v1" {
			t.Fatalf("bundle changed %q %v", raw, err)
		}
		assertNoSnap(t, parent)
	})
	t.Run("dotdot", func(t *testing.T) {
		parent := t.TempDir()
		outside := filepath.Join(parent, "outside")
		if err := os.Mkdir(outside, 0o700); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(outside, "marker")
		if err := os.WriteFile(marker, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		bundle := filepath.Join(parent, "Fixture.app")
		tool := frameworkTool(bundle)
		writeFile(t, tool, "tool-v1")
		if err := os.Symlink("../../outside", filepath.Join(bundle, "Contents", "escape")); err != nil {
			t.Fatal(err)
		}
		_, err := Take(bundle, "")
		if !errors.Is(err, errLinkEscape) {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(marker)
		if err != nil || string(raw) != "keep" {
			t.Fatalf("outside changed %q %v", raw, err)
		}
		body, err := os.ReadFile(tool)
		if err != nil || string(body) != "tool-v1" {
			t.Fatal("bundle was written")
		}
		assertNoSnap(t, parent)
	})
}

func TestRestoreDoesNotWriteThroughSymlink(t *testing.T) {
	parent := t.TempDir()
	bundle := filepath.Join(parent, "Fixture.app")
	safe := filepath.Join(bundle, "Contents", "safe.txt")
	writeFile(t, safe, "orig")
	snap, err := Take(bundle, "")
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(parent, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(outside, "marker")
	if err := os.WriteFile(marker, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	contents := filepath.Join(bundle, "Contents")
	if err := os.RemoveAll(contents); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, contents); err != nil {
		t.Fatal(err)
	}
	if err := snap.Restore(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(marker)
	if err != nil || string(raw) != "keep" {
		t.Fatalf("outside changed %q %v", raw, err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "safe.txt")); !os.IsNotExist(err) {
		t.Fatal("restore wrote through the symlink")
	}
	fi, err := os.Lstat(contents)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		t.Fatalf("Contents was not restored as a directory: %v %v", fi, err)
	}
	body, err := os.ReadFile(safe)
	if err != nil || string(body) != "orig" {
		t.Fatalf("safe %q %v", body, err)
	}
}

func TestObjectPathsDedupLinkedLibraries(t *testing.T) {
	bundle := demoBundle(t)
	order := []adapters.SignSlot{
		{Rel: "Contents/Frameworks/Demo.framework/Versions/A/Libraries", Files: true},
		{Rel: "Contents/Frameworks/Demo.framework/Libraries", Files: true},
		{Rel: "Contents/Frameworks/Demo.framework/Versions/A/Libraries/libdemo.dylib"},
	}
	got, err := objectPaths(bundle, order)
	if err != nil {
		t.Fatal(err)
	}
	demo, other := 0, 0
	for _, p := range got {
		slash := filepath.ToSlash(p)
		switch {
		case strings.HasSuffix(slash, "/libdemo.dylib"):
			demo++
			if !strings.Contains(slash, "/Versions/A/Libraries/") {
				t.Fatalf("signed through the link: %s", p)
			}
		case strings.HasSuffix(slash, "/libother.dylib"):
			other++
			if !strings.Contains(slash, "/Versions/A/Libraries/") {
				t.Fatalf("signed through the link: %s", p)
			}
		}
	}
	if demo != 1 || other != 1 {
		t.Fatalf("paths %v", got)
	}
}

func TestGuardRefusesMissingSignOrder(t *testing.T) {
	bundle := t.TempDir()
	marker := filepath.Join(bundle, "marker")
	if err := os.WriteFile(marker, []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	called := false
	err := Guard(context.Background(), GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", WillWrite: true,
		Run: func(context.Context, string, []string) ([]byte, error) {
			t.Fatal("runner called")
			return nil, nil
		},
	}, func() error {
		called = true
		return os.WriteFile(marker, []byte("x"), 0o644)
	})
	if !errors.Is(err, ErrNoOrder) || called {
		t.Fatalf("err %v called %v", err, called)
	}
	raw, err := os.ReadFile(marker)
	if err != nil || string(raw) != "v" {
		t.Fatalf("bundle changed %q %v", raw, err)
	}
}

func TestGuardWritesWhenResignNotNeeded(t *testing.T) {
	called := false
	err := Guard(context.Background(), GuardRequest{GOOS: "darwin"}, func() error {
		called = true
		return nil
	})
	if err != nil || !called {
		t.Fatalf("err %v called %v", err, called)
	}
}

func TestObjectPathsRejectsMissingOrEscapingSlot(t *testing.T) {
	bundle := demoBundle(t)
	if _, err := objectPaths(bundle, []adapters.SignSlot{{Rel: "Contents/Missing.app"}}); !errors.Is(err, ErrSign) {
		t.Fatalf("missing slot: %v", err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(bundle, "Contents", "evil")); err != nil {
		t.Fatal(err)
	}
	if _, err := objectPaths(bundle, []adapters.SignSlot{{Rel: "Contents/evil"}}); !errors.Is(err, ErrSign) {
		t.Fatalf("escaping slot: %v", err)
	}
}

func TestGuardRefusesMissingSignSlot(t *testing.T) {
	bundle := t.TempDir()
	marker := filepath.Join(bundle, "marker")
	if err := os.WriteFile(marker, []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	called := false
	err := Guard(context.Background(), GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", WillWrite: true,
		Order: []adapters.SignSlot{{Rel: "Contents/Missing.app"}},
		Run: func(context.Context, string, []string) ([]byte, error) {
			return []byte("  1) AAAA \"Fixture Sign Identity\"\n"), nil
		},
	}, func() error {
		called = true
		return os.WriteFile(marker, []byte("x"), 0o644)
	})
	if !errors.Is(err, ErrSign) || called {
		t.Fatalf("err %v called %v", err, called)
	}
	raw, rerr := os.ReadFile(marker)
	if rerr != nil || string(raw) != "v" {
		t.Fatalf("bundle changed %q %v", raw, rerr)
	}
	ents, rerr := os.ReadDir(filepath.Dir(bundle))
	if rerr != nil {
		t.Fatal(rerr)
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tether-bundle-snap-") {
			t.Fatalf("snapshot written: %s", e.Name())
		}
	}
}

func TestGuardKeepsSnapshotWhenRestoreFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("snapshot permission failure is a unix check")
	}
	root, err := os.MkdirTemp("", "guard-restore-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	bundle := filepath.Join(root, "Fixture.app")
	if err := os.MkdirAll(bundle, 0o755); err != nil {
		t.Fatal(err)
	}
	plist := filepath.Join(bundle, "Info.plist")
	if err := os.WriteFile(plist, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, takeErr := Take(bundle, "")
	if takeErr != nil {
		t.Fatal(takeErr)
	}
	if err := os.WriteFile(plist, []byte("damaged"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(snap.tree); err != nil {
		t.Fatal(err)
	}
	writeErr := errors.New("write failed")
	err = joinRestore(snap, writeErr)
	if !errors.Is(err, writeErr) {
		t.Fatalf("missing write error: %v", err)
	}
	if err.Error() == writeErr.Error() {
		t.Fatalf("restore error was not joined: %v", err)
	}
	info, lerr := os.Lstat(snap.dir)
	if lerr != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("snapshot %v %v", info, lerr)
	}
	_ = os.RemoveAll(snap.dir)
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func TestRecoverRestoresMarkedSnapshot(t *testing.T) {
	bundle := demoBundle(t)
	lib := frameworkLib(bundle)
	snap, err := Take(bundle, "")
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(filepath.Dir(bundle), ".tether-bundle-snap-other")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lib, []byte("changed"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Recover(bundle, ""); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(lib)
	if err != nil || string(body) != machoStub("lib-v1") {
		t.Fatalf("lib %q %v", body, err)
	}
	if _, err := os.Lstat(snap.dir); !os.IsNotExist(err) {
		t.Fatalf("marked snapshot kept: %v", err)
	}
	if _, err := os.Lstat(other); err != nil {
		t.Fatalf("unmarked snapshot removed: %v", err)
	}
}

func TestRecoverFindsSnapshotInSnapDir(t *testing.T) {
	bundle := demoBundle(t)
	lib := frameworkLib(bundle)
	snap, err := Take(bundle, "")
	if err != nil {
		t.Fatal(err)
	}
	alt := t.TempDir()
	if err := os.Rename(snap.dir, filepath.Join(alt, filepath.Base(snap.dir))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lib, []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Recover(bundle, ""); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(lib)
	if err != nil || string(body) != "changed" {
		t.Fatalf("parent scan restored %q %v", body, err)
	}
	if err := Recover(bundle, alt); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(lib)
	if err != nil || string(body) != machoStub("lib-v1") {
		t.Fatalf("snap dir restore %q %v", body, err)
	}
}

func TestFilesSlotSkipsNonMachO(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "Fixture.app")
	libDir := filepath.Join(bundle, "Contents", "Frameworks", "Electron Framework.framework", "Versions", "A", "Libraries")
	dylib := filepath.Join(libDir, "libdemo.dylib")
	fat := filepath.Join(libDir, "libfat.dylib")
	jsonPath := filepath.Join(libDir, "vk_swiftshader_icd.json")
	classPath := filepath.Join(libDir, "Skip.class")
	helper := filepath.Join(bundle, "Contents", "Frameworks", "Electron Framework.framework", "Versions", "A", "Helpers", "chrome_crashpad_handler")
	writeFile(t, dylib, machoStub("lib"))
	writeFile(t, fat, string([]byte{0xCA, 0xFE, 0xBA, 0xBE, 0, 0, 0, 1}))
	writeFile(t, jsonPath, "{\"file_format_version\":\"1.0.0\"}\n")
	writeFile(t, classPath, string([]byte{0xCA, 0xFE, 0xBA, 0xBE, 0, 0, 0, 50}))
	writeFile(t, helper, "not-macho")
	order := []adapters.SignSlot{
		{Rel: "Contents/Frameworks/Electron Framework.framework/Versions/A/Libraries", Files: true},
		{Rel: "Contents/Frameworks/Electron Framework.framework/Versions/A/Helpers/chrome_crashpad_handler"},
		{Rel: "."},
	}
	got, err := objectPaths(bundle, order)
	if err != nil {
		t.Fatal(err)
	}
	sawDylib, sawFat, sawHelper, sawBundle := false, false, false, false
	for _, p := range got {
		slash := filepath.ToSlash(p)
		switch {
		case strings.HasSuffix(slash, "/libdemo.dylib"):
			sawDylib = true
		case strings.HasSuffix(slash, "/libfat.dylib"):
			sawFat = true
		case strings.HasSuffix(slash, "/chrome_crashpad_handler"):
			sawHelper = true
		case p == bundle:
			sawBundle = true
		default:
			t.Fatalf("unexpected sign path %s", p)
		}
		if strings.Contains(slash, "vk_swiftshader") || strings.HasSuffix(slash, ".class") || strings.HasSuffix(slash, ".json") {
			t.Fatalf("non-Mach-O path %s", p)
		}
	}
	if !sawDylib || !sawFat || !sawHelper || !sawBundle {
		t.Fatalf("paths %v", got)
	}
	var signed []string
	err = Guard(context.Background(), GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", WillWrite: true,
		Order: order, Run: func(_ context.Context, name string, args []string) ([]byte, error) {
			if strings.HasSuffix(name, "security") {
				return []byte("  1) AAAA \"Fixture Sign Identity\"\n"), nil
			}
			if len(args) > 0 {
				signed = append(signed, args[len(args)-1])
			}
			if containsArg(args, "--xml") {
				return nil, errors.New("exit status 1")
			}
			return []byte("Identifier=fixture\nCodeDirectory v=1 flags=0x10000(runtime)\n"), nil
		},
	}, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	sawLib := false
	for _, p := range signed {
		slash := filepath.ToSlash(p)
		if strings.Contains(slash, "vk_swiftshader") || strings.HasSuffix(slash, ".class") || strings.HasSuffix(slash, ".json") {
			t.Fatalf("signed non-Mach-O %s", p)
		}
		if strings.HasSuffix(slash, "/libdemo.dylib") {
			sawLib = true
		}
	}
	if !sawLib {
		t.Fatal("Mach-O library was not signed")
	}
	raw, err := os.ReadFile(jsonPath)
	if err != nil || string(raw) != "{\"file_format_version\":\"1.0.0\"}\n" {
		t.Fatalf("json %q %v", raw, err)
	}
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "libevil.dylib"), machoStub("evil"))
	if err := os.Symlink(filepath.Join(outside, "libevil.dylib"), filepath.Join(libDir, "libevil.dylib")); err != nil {
		t.Fatal(err)
	}
	if _, err := objectPaths(bundle, order); !errors.Is(err, ErrSign) {
		t.Fatalf("escaping library: %v", err)
	}
}

func TestGuardRecoversBeforeReadPlan(t *testing.T) {
	bundle := demoBundle(t)
	lib := frameworkLib(bundle)
	snap, err := Take(bundle, "")
	if err != nil {
		t.Fatal(err)
	}
	alt := t.TempDir()
	if err := os.Rename(snap.dir, filepath.Join(alt, filepath.Base(snap.dir))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lib, []byte("damaged"), 0o644); err != nil {
		t.Fatal(err)
	}
	var saw []string
	err = Guard(context.Background(), GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", WillWrite: true,
		Order: []adapters.SignSlot{{Rel: "."}}, SnapDir: alt,
		Run: signingRunner(t, func() {
			body, rerr := os.ReadFile(lib)
			if rerr != nil {
				t.Error(rerr)
				return
			}
			saw = append(saw, string(body))
		}),
	}, func() error {
		return os.WriteFile(lib, []byte("patched"), 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(saw) == 0 || saw[0] != machoStub("lib-v1") {
		t.Fatalf("first codesign read %q", saw)
	}
	for _, body := range saw {
		if body == "damaged" {
			t.Fatal("codesign saw the damaged bundle")
		}
	}
	body, err := os.ReadFile(lib)
	if err != nil || string(body) != "patched" {
		t.Fatalf("after guard %q %v", body, err)
	}
}

func TestGuardRestoresWhenCommitFails(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "Fixture.app")
	marker := filepath.Join(bundle, "marker")
	writeFile(t, marker, "original")
	saveErr := errors.New("save failed")
	err := Guard(context.Background(), GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", WillWrite: true,
		Order: []adapters.SignSlot{{Rel: "."}},
		Run:   signingRunner(t, nil),
		Commit: func() error {
			return saveErr
		},
	}, func() error {
		return os.WriteFile(marker, []byte("patched"), 0o644)
	})
	if !errors.Is(err, saveErr) {
		t.Fatalf("err %v", err)
	}
	body, rerr := os.ReadFile(marker)
	if rerr != nil || string(body) != "original" {
		t.Fatalf("marker %q %v", body, rerr)
	}
}

func TestSignatureKindSelfSignedIsNotOfficial(t *testing.T) {
	bundle := t.TempDir()
	kind, official := SignatureKind(context.Background(), bundle, "Fixture Sign Identity", true, func(context.Context, string, []string) ([]byte, error) {
		return []byte("Identifier=fixture\nAuthority=Other Cert\n"), nil
	})
	if kind != "off" || official {
		t.Fatalf("self-signed %s official %v", kind, official)
	}
}

func TestSignatureKindAppleChainIsOfficial(t *testing.T) {
	bundle := t.TempDir()
	kind, official := SignatureKind(context.Background(), bundle, "Fixture Sign Identity", true, func(context.Context, string, []string) ([]byte, error) {
		return []byte("Identifier=fixture\nAuthority=Developer ID Certification Authority\nAuthority=Apple Root CA\n"), nil
	})
	if kind != "official" || !official {
		t.Fatalf("apple chain %s official %v", kind, official)
	}
	kind, official = SignatureKind(context.Background(), bundle, "Fixture Sign Identity", true, func(context.Context, string, []string) ([]byte, error) {
		return []byte("Identifier=fixture\nAuthority=Fixture Sign Identity\nAuthority=Apple Root CA\nAuthority=Developer ID Certification Authority\n"), nil
	})
	if kind != "configured" || official {
		t.Fatalf("configured %s official %v", kind, official)
	}
}

func TestReadPlanEmptyEntitlementsAreNotAFailure(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "Fixture.app")
	if err := os.MkdirAll(bundle, 0o755); err != nil {
		t.Fatal(err)
	}
	plan, err := ReadPlan(context.Background(), bundle, "Fixture Sign Identity", func(_ context.Context, _ string, args []string) ([]byte, error) {
		if containsArg(args, "--xml") {
			return nil, errors.New("exit status 1")
		}
		return []byte("Identifier=fixture\n"), nil
	}, []adapters.SignSlot{{Rel: "."}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.objects) != 1 || len(plan.objects[0].keys) != 0 {
		t.Fatalf("plan %+v", plan.objects)
	}
}

func TestReadPlanEntitlementFailureIsErrSign(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "Fixture.app")
	if err := os.MkdirAll(bundle, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := ReadPlan(context.Background(), bundle, "Fixture Sign Identity", func(_ context.Context, _ string, args []string) ([]byte, error) {
		if containsArg(args, "--xml") {
			return []byte("internal error in Code Signing subsystem\n"), errors.New("codesign failed")
		}
		return []byte("Identifier=fixture\n"), nil
	}, []adapters.SignSlot{{Rel: "."}})
	if !errors.Is(err, ErrSign) {
		t.Fatalf("err %v", err)
	}
}

func TestRecoverDeletesCommittedSnapshot(t *testing.T) {
	bundle := demoBundle(t)
	lib := frameworkLib(bundle)
	snap, err := Take(bundle, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lib, []byte("signed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snap.dir, SnapCommittedName), []byte("committed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Recover(bundle, ""); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(lib)
	if err != nil || string(body) != "signed" {
		t.Fatalf("committed snapshot was restored: %q %v", body, err)
	}
	if _, err := os.Lstat(snap.dir); !os.IsNotExist(err) {
		t.Fatalf("committed snapshot kept: %v", err)
	}
}

func TestGuardRecoversWhenIdentityIsRefused(t *testing.T) {
	bundle := demoBundle(t)
	lib := frameworkLib(bundle)
	snap, err := Take(bundle, "")
	if err != nil {
		t.Fatal(err)
	}
	alt := t.TempDir()
	if err := os.Rename(snap.dir, filepath.Join(alt, filepath.Base(snap.dir))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lib, []byte("damaged"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = Guard(context.Background(), GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: "Fixture Sign Identity", WillWrite: true,
		Order: []adapters.SignSlot{{Rel: "."}}, SnapDir: alt,
		Run: func(_ context.Context, name string, args []string) ([]byte, error) {
			if strings.HasSuffix(name, "security") {
				return []byte("     0 valid identities found\n"), nil
			}
			t.Fatalf("signed after a refused identity: %s %v", name, args)
			return nil, nil
		},
	}, func() error {
		t.Fatal("write ran")
		return nil
	})
	if !errors.Is(err, ErrIdentity) {
		t.Fatalf("err %v", err)
	}
	body, rerr := os.ReadFile(lib)
	if rerr != nil || string(body) != machoStub("lib-v1") {
		t.Fatalf("identity refusal left %q %v", body, rerr)
	}
}

func TestSignEntitlementsFileIsInsideTheSnapshot(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(dir, "Fixture.app")
	if err := os.MkdirAll(bundle, 0o755); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(dir, "snap")
	if err := os.Mkdir(snap, 0o700); err != nil {
		t.Fatal(err)
	}
	xml := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>fixture.entitlement.one</key><true/></dict></plist>
`
	var ent string
	p := &Plan{
		bundle: bundle, identity: "Fixture Sign Identity", entDir: snap,
		objects: []object{{
			path: bundle, identifier: "fixture", runtime: true,
			entXML: xml, keys: map[string]bool{"fixture.entitlement.one": true},
		}},
		run: func(_ context.Context, _ string, args []string) ([]byte, error) {
			if !containsArg(args, "--sign") {
				goto respond
			}
			for i, a := range args {
				if a == "--entitlements" && i+1 < len(args) {
					path := args[i+1]
					if path == "-" {
						continue
					}
					ent = path
					if !strings.HasPrefix(ent, snap+string(os.PathSeparator)) {
						t.Fatalf("entitlements file %s", ent)
					}
					if _, err := os.Stat(ent); err != nil {
						t.Fatal(err)
					}
				}
			}
		respond:
			if containsArg(args, "--xml") {
				return []byte(xml), nil
			}
			return []byte("Identifier=fixture\nCodeDirectory v=1 flags=0x10000(runtime)\n"), nil
		},
	}
	if err := p.Sign(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ent == "" {
		t.Fatal("no entitlements file")
	}
	if _, err := os.Stat(ent); !os.IsNotExist(err) {
		t.Fatalf("entitlements file kept: %v", err)
	}
}

func TestOrderForRegisteredVersions(t *testing.T) {
	if got := OrderFor("3.23.12"); got != nil {
		t.Fatalf("3.23.12 %+v", got)
	}
	if got := OrderFor("9.9.9"); got != nil {
		t.Fatalf("unknown %+v", got)
	}
	for _, v := range []string{"3.32.24", "3.32.25"} {
		got := OrderFor(v)
		if len(got) == 0 || got[len(got)-1].Rel != "." {
			t.Fatalf("%s %+v", v, got)
		}
	}
}

func demoBundle(t *testing.T) string {
	t.Helper()
	bundle := filepath.Join(t.TempDir(), "Fixture.app")
	base := filepath.Join(bundle, "Contents", "Frameworks", "Demo.framework")
	writeFile(t, filepath.Join(base, "Versions", "A", "Libraries", "libdemo.dylib"), machoStub("lib-v1"))
	writeFile(t, filepath.Join(base, "Versions", "A", "Libraries", "libother.dylib"), machoStub("other-v1"))
	writeFile(t, frameworkTool(bundle), "tool-v1")
	link(t, filepath.Join(base, "Versions", "Current"), "A")
	link(t, filepath.Join(base, "Versions", "A", "relup"), "../Current")
	link(t, filepath.Join(base, "Libraries"), "Versions/Current/Libraries")
	link(t, filepath.Join(base, "Resources"), "Versions/Current/Resources")
	link(t, filepath.Join(base, "Helpers"), "Versions/Current/Helpers")
	link(t, filepath.Join(base, "Demo"), "Versions/Current/Demo")
	return bundle
}

func frameworkTool(bundle string) string {
	return filepath.Join(bundle, "Contents", "MacOS", "tool")
}

func frameworkLib(bundle string) string {
	return filepath.Join(bundle, "Contents", "Frameworks", "Demo.framework", "Versions", "A", "Libraries", "libdemo.dylib")
}

func frameworkLinks(root string) map[string]string {
	base := filepath.Join(root, "Contents", "Frameworks", "Demo.framework")
	return map[string]string{
		filepath.Join(base, "Versions", "Current"):    "A",
		filepath.Join(base, "Versions", "A", "relup"): "../Current",
		filepath.Join(base, "Libraries"):              "Versions/Current/Libraries",
		filepath.Join(base, "Resources"):              "Versions/Current/Resources",
		filepath.Join(base, "Helpers"):                "Versions/Current/Helpers",
		filepath.Join(base, "Demo"):                   "Versions/Current/Demo",
	}
}

func assertFrameworkLinks(t *testing.T, root string) {
	t.Helper()
	for path, target := range frameworkLinks(root) {
		assertLink(t, path, target)
	}
}

func mutateFramework(t *testing.T, bundle string) {
	t.Helper()
	tool := frameworkTool(bundle)
	if err := os.WriteFile(tool, []byte("mutated"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tool, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(frameworkLib(bundle), []byte("mutated-lib"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(bundle, "Contents", "added.txt"), "new")
	writeFile(t, filepath.Join(bundle, "Contents", "New", "nested.txt"), "nested")
	base := filepath.Join(bundle, "Contents", "Frameworks", "Demo.framework")
	libs := filepath.Join(base, "Libraries")
	if err := os.Remove(libs); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(libs, []byte("not-a-link"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertFrameworkRestored(t *testing.T, bundle string) {
	t.Helper()
	assertFrameworkLinks(t, bundle)
	tool := frameworkTool(bundle)
	body, err := os.ReadFile(tool)
	if err != nil || string(body) != "tool-v1" {
		t.Fatalf("tool %q %v", body, err)
	}
	info, err := os.Lstat(tool)
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("tool mode %v %v", info, err)
	}
	libBody, err := os.ReadFile(frameworkLib(bundle))
	if err != nil || string(libBody) != machoStub("lib-v1") {
		t.Fatalf("lib %q %v", libBody, err)
	}
	libInfo, err := os.Lstat(frameworkLib(bundle))
	if err != nil || libInfo.Mode().Perm() != 0o755 {
		t.Fatalf("lib mode %v %v", libInfo, err)
	}
	if _, err := os.Lstat(filepath.Join(bundle, "Contents", "added.txt")); !os.IsNotExist(err) {
		t.Fatal("added file was kept")
	}
	if _, err := os.Lstat(filepath.Join(bundle, "Contents", "New", "nested.txt")); !os.IsNotExist(err) {
		t.Fatal("added nested file was kept")
	}
	if _, err := os.Lstat(filepath.Join(bundle, "Contents", "New")); !os.IsNotExist(err) {
		t.Fatal("added directory was kept")
	}
}

func assertLink(t *testing.T, path, target string) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is not a symlink", path)
	}
	got, err := os.Readlink(path)
	if err != nil || got != target {
		t.Fatalf("%s -> %q, want %q (%v)", path, got, target, err)
	}
}

func assertNoSnap(t *testing.T, parent string) {
	t.Helper()
	ents, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tether-bundle-snap-") {
			t.Fatalf("snapshot left at %s", e.Name())
		}
	}
}

func machoStub(body string) string {
	return string([]byte{0xCF, 0xFA, 0xED, 0xFE}) + body
}

func signingRunner(t *testing.T, onDV func()) Command {
	t.Helper()
	return func(_ context.Context, name string, args []string) ([]byte, error) {
		if strings.HasSuffix(name, "security") {
			return []byte("  1) AAAA \"Fixture Sign Identity\"\n"), nil
		}
		if containsArg(args, "-dv") {
			if onDV != nil {
				onDV()
			}
			return []byte("Identifier=fixture\nCodeDirectory v=1 flags=0x10000(runtime)\n"), nil
		}
		if containsArg(args, "--xml") {
			return nil, errors.New("exit status 1")
		}
		return []byte("ok\n"), nil
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func link(t *testing.T, path, target string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}
