//go:build windows

package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openabstractions/abstraction-identity/fileid"
)

type packObservation struct {
	key  string
	mode fs.FileMode
	time time.Time
	body string
}

func observePack(t *testing.T, dir string) map[string]packObservation {
	t.Helper()
	got := map[string]packObservation{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// Directory enumeration can still report a fixture's previous mtime.
		// Read metadata and bytes through the file named by this entry.
		held, err := fileid.Open(t.Context(), fileid.Self, path, fileid.Options{
			Links: fileid.RefuseLinks, Read: !entry.IsDir(),
		})
		if err != nil {
			return err
		}
		defer held.Close()
		info, err := held.File().Stat()
		if err != nil {
			return err
		}
		var data []byte
		if !info.IsDir() {
			data, err = io.ReadAll(held.File())
			if err != nil {
				return err
			}
		}
		got[path] = packObservation{held.FileID().Key(), info.Mode(), info.ModTime(), string(data)}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestNodePackPreflightsEveryFileBeforePlacement(t *testing.T) {
	for _, changed := range []string{"00.txt", "40.py", "zz.txt"} {
		t.Run(changed, func(t *testing.T) {
			root := t.TempDir()
			local := filepath.Join(root, "Local")
			source := filepath.Dir(hostConnector(portableCopy(t, filepath.Join(root, "s"), "connector")))
			base := portableCopy(t, filepath.Join(root, "t"), "connector")
			target := filepath.Dir(hostConnector(base))
			for _, name := range []string{"00.txt", "40.py", "zz.txt", "nest/doc.txt"} {
				writeFixture(t, filepath.Join(source, name), "package member")
			}
			writeFixture(t, filepath.Join(target, changed), "person's edition")
			writeFixture(t, filepath.Join(target, "notes.txt"), "not a member")
			before := observePack(t, filepath.Dir(target))
			if err := copyFixturePack(t, t.Context(), local, source, base); !errors.Is(err, errNodePackDiffers) {
				t.Fatalf("placement with a changed %s: %v", changed, err)
			}
			if after := observePack(t, filepath.Dir(target)); !maps.Equal(before, after) {
				t.Fatalf("refusal changed the target: %v -> %v", before, after)
			}
		})
	}
}

func TestNodePackTargetPreflightPreservesCancellation(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "keep.py"), "person's file")
	before := observePack(t, dir)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, end := context.WithDeadline(t.Context(), time.Time{})
	defer end()
	for _, ctx := range []context.Context{cancelled, expired} {
		plan := &packPlan{items: []packFilePlan{{nodePackMember: nodePackMember{dir: true}}}}
		err := preflightPackTarget(ctx, dir, plan, nil, nil)
		if !errors.Is(err, ctx.Err()) || errors.Is(err, errNodePackDiffers) ||
			!errors.Is(formatPlacementError(dir, err), ctx.Err()) ||
			!errors.Is(connectPlacementRefusal(dir, err), ctx.Err()) {
			t.Fatalf("preflight %v became %v", ctx.Err(), err)
		}
		if strings.Contains(formatPlacementError(dir, err).Error(), "Some new files may remain") {
			t.Fatalf("preflight reported possible placement: %v", formatPlacementError(dir, err))
		}
		if after := observePack(t, dir); !maps.Equal(before, after) {
			t.Fatalf("cancelled preflight changed the target: %v -> %v", before, after)
		}
	}
}

type cancelAtPackFile struct {
	context.Context
	cancel context.CancelFunc
	path   string
}

func (c cancelAtPackFile) Err() error {
	if _, err := os.Stat(c.path); err == nil {
		c.cancel()
	}
	return c.Context.Err()
}

func TestNodePackCancellationAfterPublicationKeepsItsCauseAndWarning(t *testing.T) {
	root := t.TempDir()
	local := filepath.Join(root, "Local")
	source := filepath.Dir(hostConnector(portableCopy(t, filepath.Join(root, "s"), "connector")))
	base := portableCopy(t, filepath.Join(root, "t"), "connector")
	target := filepath.Dir(hostConnector(base))
	for _, name := range []string{"a.py", "z.py"} {
		writeFixture(t, filepath.Join(source, name), "incoming")
	}
	first := filepath.Join(target, "a.py")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := copyFixturePack(t, cancelAtPackFile{ctx, cancel, first}, local, source, base)
	personError := formatPlacementError(target, err)
	connectError := connectPlacementRefusal(target, err)
	var refused *refusal
	if !errors.Is(personError, context.Canceled) || !strings.Contains(personError.Error(), "Some new files may remain") ||
		!errors.Is(connectError, context.Canceled) || !errors.As(connectError, &refused) ||
		!strings.Contains(refused.detail, "Some new files may remain") {
		t.Fatalf("placement cancellation %v, Finish %v, Connect %v", err, personError, connectError)
	}
	if _, err := os.Stat(first); err != nil {
		t.Fatalf("the already created file was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "z.py")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a later file was created: %v", err)
	}
}

func TestNodePackAddsToAnEmptyHostAndReusesIdenticalFiles(t *testing.T) {
	root := t.TempDir()
	local := filepath.Join(root, "Local")
	source := filepath.Dir(hostConnector(portableCopy(t, filepath.Join(root, "s"), "connector")))
	writeFixture(t, filepath.Join(source, "nested", "member.py"), "member")
	base := filepath.Join(root, "t")
	target := filepath.Dir(hostConnector(base))
	writeFixture(t, filepath.Join(base, "custom_nodes", "other.txt"), "person's file")
	if err := copyFixturePack(t, t.Context(), local, source, base); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(target, "nested", "member.py")); err != nil || string(data) != "member" {
		t.Fatalf("new member: %q, %v", data, err)
	}
	before := observePack(t, filepath.Dir(target))
	if err := copyFixturePack(t, t.Context(), local, source, base); err != nil {
		t.Fatal(err)
	}
	if after := observePack(t, filepath.Dir(target)); !maps.Equal(before, after) {
		t.Fatalf("identical retry changed the target: %v -> %v", before, after)
	}
}

func TestNodePackKeepsALateFileAndRefusesAChangedParent(t *testing.T) {
	for _, change := range []string{"late file", "changed parent", "cancelled"} {
		t.Run(change, func(t *testing.T) {
			root := t.TempDir()
			local := filepath.Join(root, "Local")
			source := filepath.Dir(hostConnector(portableCopy(t, filepath.Join(root, "s"), "connector")))
			base := portableCopy(t, filepath.Join(root, "t"), "connector")
			target := filepath.Dir(hostConnector(base))
			writeFixture(t, filepath.Join(source, "nested", "member.py"), "incoming")
			writeFixture(t, filepath.Join(target, "nested", "notes.txt"), "person's file")
			members, err := nodePackTree(t.Context(), source)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := planNodePack(t.Context(), source, target, members, digestOf("connector"), nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch change {
			case "late file":
				writeFixture(t, filepath.Join(target, "nested", "member.py"), "person's late file")
			case "changed parent":
				if err := os.Rename(filepath.Join(target, "nested"), filepath.Join(root, "earlier")); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(target, "nested", "notes.txt"), "another directory")
			case "cancelled":
				cancel()
			}
			before := observePack(t, root)
			if err := applyNodePack(ctx, local, source, target, plan); err == nil {
				t.Fatal("placement accepted", change)
			}
			if after := observePack(t, root); !maps.Equal(before, after) {
				t.Fatalf("refusal changed fixture: %v -> %v", before, after)
			}
		})
	}
}

func TestNodePackRefusesAnUnclearPlacementRootBetweenFiles(t *testing.T) {
	root := t.TempDir()
	local := filepath.Join(root, "Local")
	source := filepath.Dir(hostConnector(portableCopy(t, filepath.Join(root, "s"), "connector")))
	base := portableCopy(t, filepath.Join(root, "t"), "connector")
	target := filepath.Dir(hostConnector(base))
	for _, name := range []string{"a.py", "z.py"} {
		writeFixture(t, filepath.Join(source, name), "incoming")
	}
	members, err := nodePackTree(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planNodePack(t.Context(), source, target, members, digestOf("connector"), nil)
	if err != nil {
		t.Fatal(err)
	}
	targetParent := filepath.Dir(target)
	key, err := packDirectoryKey(t.Context(), targetParent)
	if err != nil {
		t.Fatal(err)
	}
	folders := map[string]string{targetParent: key}
	found := false
	var dispatched bool
	for _, item := range plan.items {
		if item.rel == "z.py" {
			// A fixed root was genuinely absent for a.py. The new
			// occurrence is a file, and cannot prove an ordinary folder.
			writeFixture(t, filepath.Join(local, oaBuildNativeRoot), "unclear root")
			before := observePack(t, target)
			if err := addPackMember(t.Context(), local, source, target, folders, item, &dispatched); err == nil {
				t.Fatal("late unclear root allowed publication")
			}
			if after := observePack(t, target); !maps.Equal(before, after) {
				t.Fatalf("refusal changed the target: %v -> %v", before, after)
			}
			found = true
			break
		}
		if err := addPackMember(t.Context(), local, source, target, folders, item, &dispatched); err != nil {
			t.Fatal(err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(target, "a.py")); !found || err != nil || string(data) != "incoming" {
		t.Fatalf("first publication: %q, err %v, tested late member %t", data, err, found)
	}
}

func TestNodePackRefusesAnUnprovenLongPathBeforeAddingFiles(t *testing.T) {
	root := t.TempDir()
	local := filepath.Join(root, "Local")
	source := filepath.Dir(hostConnector(portableCopy(t, filepath.Join(root, "s"), "connector")))
	base := portableCopy(t, filepath.Join(root, "target-with-a-longer-name"), "connector")
	target := filepath.Dir(hostConnector(base))
	name := strings.Repeat("x", 259-len(target))
	writeFixture(t, filepath.Join(source, name), "file with a long destination")
	before := observePack(t, target)
	if err := copyFixturePack(t, t.Context(), local, source, base); err == nil {
		t.Fatal("placement admitted an unproven long path")
	}
	if after := observePack(t, target); !maps.Equal(before, after) {
		t.Fatalf("refusal changed the target: %v -> %v", before, after)
	}
}

// copyFixturePack places the pack from source into base with this account's
// record folder present, as it is for every installed account.
func copyFixturePack(t *testing.T, ctx context.Context, local, source, base string) error {
	t.Helper()
	if err := os.MkdirAll(local, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := copyNodePack(ctx, local, source, base, digestOf("connector"), "0.9.0")
	return err
}
