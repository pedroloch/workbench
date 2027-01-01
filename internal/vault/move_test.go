package vault

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/pedroloch/workbench/internal/testutil"
)

func moveFixture(t *testing.T) (*Store, *Store) {
	t.Helper()
	stores := []*Store{}
	for _, name := range []string{"source", "destination"} {
		s, err := Init(filepath.Join(t.TempDir(), name), &testutil.Ring{}, InitOptions{})
		if err != nil {
			t.Fatal(err)
		}
		stores = append(stores, s)
	}
	fill(t, stores[0], map[string]Entry{
		".service.token": synthetic("SYNTHETIC-TOKEN <&>", true),
		".service.host":  synthetic("example.invalid", false),
		".services":      synthetic("SYNTHETIC-NEIGHBOR", true),
		".list[0]":       synthetic("SYNTHETIC-FIRST", true),
		".list[1]":       synthetic("SYNTHETIC-SECOND", true),
	})
	return stores[0], stores[1]
}

func synthetic(value string, secret bool) Entry {
	b, _ := json.Marshal(value)
	return Entry{b, secret}
}

func fill(t *testing.T, s *Store, entries map[string]Entry) {
	t.Helper()
	if err := s.Update(func(d *Document) error { maps.Copy(d.Entries, entries); return nil }); err != nil {
		t.Fatal(err)
	}
}

func entries(t *testing.T, s *Store) map[string]Entry {
	t.Helper()
	d, err := s.View()
	if err != nil {
		t.Fatal(err)
	}
	return d.Entries
}

func under(p string, all map[string]Entry) map[string]Entry {
	found := map[string]Entry{}
	for key, e := range all {
		if Contains(p, key) {
			found[key] = e
		}
	}
	return found
}

func same(a, b map[string]Entry) bool { return reflect.DeepEqual(a, b) }

func TestMoveTakesChildrenWithClassificationAndNothingElse(t *testing.T) {
	from, to := moveFixture(t)
	before := entries(t, from)
	count, err := Move(from, to, ".service", false)
	if err != nil || count != 2 {
		t.Fatal(count, err)
	}
	if !same(entries(t, to), under(".service", before)) {
		t.Fatal("destination differs from what the source had")
	}
	left := entries(t, from)
	if len(left) != 3 || len(under(".service", left)) != 0 || !same(under(".services", left), under(".services", before)) {
		t.Fatal("source kept moved values or lost others")
	}
	var missing NotFound
	if _, err := Move(from, to, ".service", false); !errors.As(err, &missing) {
		t.Fatal("moving a missing path was accepted", err)
	}
}

func TestMoveRefusesAnOccupiedDestinationAndReplacesOnlyTheSamePaths(t *testing.T) {
	from, to := moveFixture(t)
	fill(t, to, map[string]Entry{
		".service.token": synthetic("SYNTHETIC-OLD", false),
		".service.extra": synthetic("SYNTHETIC-ONLY-HERE", true),
	})
	source, destination := entries(t, from), entries(t, to)
	if _, err := Move(from, to, ".service", false); err == nil || strings.Contains(err.Error(), "SYNTHETIC") {
		t.Fatal("occupied destination accepted or value disclosed", err)
	}
	if _, err := Move(from, to, ".service.host", false); err != nil {
		t.Fatal("a free sibling path was refused", err)
	}
	fill(t, from, map[string]Entry{".service.host": source[".service.host"]})
	if _, err := Move(from, to, ".service", true); err != nil {
		t.Fatal(err)
	}
	expected := under(".service", source)
	expected[".service.extra"] = destination[".service.extra"]
	if !same(entries(t, to), expected) {
		t.Fatal("replacement lost a value or kept an old one")
	}
}

func TestMoveRefusesStructuresEitherVaultCannotSave(t *testing.T) {
	for name, test := range map[string]struct {
		path        string
		destination map[string]Entry
	}{
		"source would have a hole in an array":      {".list[0]", nil},
		"destination would start an array at one":   {".list[1]", nil},
		"destination has a value above the path":    {".service.token", map[string]Entry{".service": synthetic("SYNTHETIC-PARENT", true)}},
		"destination has values below a moved leaf": {".services", map[string]Entry{".services.child": synthetic("SYNTHETIC-CHILD", true)}},
	} {
		t.Run(name, func(t *testing.T) {
			from, to := moveFixture(t)
			fill(t, to, test.destination)
			source, destination := entries(t, from), entries(t, to)
			if _, err := Move(from, to, test.path, true); err == nil {
				t.Fatal("impossible move accepted")
			}
			if !same(entries(t, from), source) || !same(entries(t, to), destination) {
				t.Fatal("refused move changed a vault")
			}
		})
	}
}

// readOnly makes every write in a vault fail while reads and its lock still work.
func readOnly(t *testing.T, s *Store) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	if err := os.Chmod(s.Dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(s.Dir, 0700) })
}

func TestMoveNeverLosesAValueWhenAStepFails(t *testing.T) {
	stop := errors.New("synthetic failure")
	tamper := func(change func(map[string]Entry)) func(*Store) (Document, error) {
		return func(to *Store) (Document, error) {
			d, err := to.View()
			change(d.Entries)
			return d, err
		}
	}
	for name, test := range map[string]struct {
		prepare  func(*testing.T, *Store, *Store)
		readBack func(*Store) (Document, error)
		copied   bool
		message  string
	}{
		"destination cannot be written": {
			prepare: func(t *testing.T, _, to *Store) { readOnly(t, to) },
			message: "the source is unchanged",
		},
		"destination cannot be read": {
			prepare: func(t *testing.T, _, to *Store) {
				if err := os.WriteFile(filepath.Join(to.Dir, "vault.age"), []byte("corrupted"), 0600); err != nil {
					t.Fatal(err)
				}
			},
			message: "cannot decrypt",
		},
		"destination cannot be read back": {
			readBack: func(*Store) (Document, error) { return Document{}, stop },
			copied:   true, message: "the source is unchanged",
		},
		"value changed in the destination": {
			readBack: tamper(func(e map[string]Entry) { e[".service.token"] = synthetic("SYNTHETIC-OTHER", true) }),
			copied:   true, message: "did not keep the same values",
		},
		"classification changed in the destination": {
			readBack: tamper(func(e map[string]Entry) { e[".service.token"] = synthetic("SYNTHETIC-TOKEN <&>", false) }),
			copied:   true, message: "did not keep the same values",
		},
		"value missing in the destination": {
			readBack: tamper(func(e map[string]Entry) { delete(e, ".service.host") }),
			copied:   true, message: "did not keep the same values",
		},
		"source cannot be written": {
			prepare: func(t *testing.T, from, _ *Store) { readOnly(t, from) },
			copied:  true, message: "the values are in the destination",
		},
	} {
		t.Run(name, func(t *testing.T) {
			from, to := moveFixture(t)
			source := entries(t, from)
			if test.prepare != nil {
				test.prepare(t, from, to)
			}
			readBack := (*Store).View
			if test.readBack != nil {
				readBack = test.readBack
			}
			count, err := move(from, to, ".service", false, readBack)
			if err == nil || count != 0 || !strings.Contains(err.Error(), test.message) || strings.Contains(err.Error(), "SYNTHETIC") {
				t.Fatal("failure not reported correctly:", count, err)
			}
			if !same(entries(t, from), source) {
				t.Fatal("failed move changed the source")
			}
			if test.copied && !same(entries(t, to), under(".service", source)) {
				t.Fatal("destination is not a complete copy")
			}
			if test.copied {
				_ = os.Chmod(from.Dir, 0700)
				if _, err := Move(from, to, ".service", true); err != nil || len(under(".service", entries(t, from))) != 0 || !same(entries(t, to), under(".service", source)) {
					t.Fatal("repeating with replace did not finish the move", err)
				}
			}
		})
	}
}

// The files at this point are what an interrupted process would leave behind.
func TestInterruptedMoveLeavesBothCopiesAndBlocksSourceWriters(t *testing.T) {
	from, to := moveFixture(t)
	source := entries(t, from)
	newer := synthetic("SYNTHETIC-NEWER", true)
	written := make(chan error, 1)
	_, err := move(from, to, ".service", false, func(checked *Store) (Document, error) {
		if checked != to {
			t.Error("the destination is not what was read back")
		}
		if !same(entries(t, from), source) || !same(entries(t, to), under(".service", source)) {
			t.Error("a value is missing between the two writes")
		}
		go func() { written <- from.Set(".service.token", newer, true) }()
		return to.View()
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if got := entries(t, from)[".service.token"]; !reflect.DeepEqual(got, newer) {
		t.Fatal("move removed a value written during it")
	}
}

func TestOppositeMovesKeepEveryValue(t *testing.T) {
	from, to := moveFixture(t)
	fill(t, to, map[string]Entry{".other.token": synthetic("SYNTHETIC-OTHER", true)})
	all := entries(t, from)
	maps.Copy(all, entries(t, to))
	var wait sync.WaitGroup
	wait.Go(func() { _, _ = Move(from, to, ".service", false) })
	wait.Go(func() { _, _ = Move(to, from, ".other", false) })
	wait.Wait()
	found := entries(t, from)
	maps.Copy(found, entries(t, to))
	if !same(found, all) {
		t.Fatal("opposite moves lost or changed a value")
	}
}
