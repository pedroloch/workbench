package app

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pedroloch/workbench/internal/testutil"
	"github.com/pedroloch/workbench/internal/ui"
	"github.com/pedroloch/workbench/internal/vault"
)

// profileHarness has a temporary home with two vaults, each one with a value at
// .where that names it, and starts in the folder project/inside.
type profileHarness struct {
	harness
	home, config, project string
	stores                map[string]*vault.Store
	global                []string
}

func profileSetup(t *testing.T) *profileHarness {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("WKB_PROFILE", "")
	os.Unsetenv("WKB_PROFILE")
	h := &profileHarness{home: home, config: filepath.Join(home, ".config", "workbench"), project: filepath.Join(home, "project"), stores: map[string]*vault.Store{}}
	if err := os.MkdirAll(filepath.Join(h.project, "inside"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(h.project, "inside"))
	h.app = New()
	h.app.Ring, h.app.Session = &testutil.Ring{}, &testutil.Session{}
	h.app.Out, h.app.Err, h.app.In = &h.out, &h.stderr, strings.NewReader("")
	for name, dir := range map[string]string{"default": h.config, "utremi": filepath.Join(h.config, "profiles", "utremi"), "other": filepath.Join(h.config, "profiles", "other")} {
		s, err := vault.Init(dir, h.app.Ring, vault.InitOptions{})
		if err != nil {
			t.Fatal(err)
		}
		h.stores[name] = s
		h.put(t, name, ".where", name, false)
	}
	return h
}

func (h *profileHarness) put(t *testing.T, profile, path, value string, secret bool) {
	t.Helper()
	b, _ := json.Marshal(value)
	if err := h.stores[profile].Set(path, vault.Entry{Value: b, Secret: secret}, true); err != nil {
		t.Fatal(err)
	}
}

// unlocked spares the slow passphrase derivation in every later command.
func (h *profileHarness) unlocked(t *testing.T, dir string) {
	t.Helper()
	s, err := vault.Open(dir, h.app.Ring, nil, func() (string, error) { return "synthetic vault passphrase", nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Unlock(h.app.Session, time.Hour); err != nil {
		t.Fatal(err)
	}
}

func (h *profileHarness) entries(t *testing.T, profile string) map[string]vault.Entry {
	t.Helper()
	d, err := h.stores[profile].View()
	if err != nil {
		t.Fatal(err)
	}
	return d.Entries
}

func (h *profileHarness) run(args ...string) int {
	h.out.Reset()
	h.stderr.Reset()
	return h.app.Run(append(append([]string{}, h.global...), args...))
}

// usePassphrase lets the commands create vaults on systems without a Keychain.
func (h *profileHarness) usePassphrase(t *testing.T) string {
	t.Helper()
	file := filepath.Join(h.home, "passphrase")
	write(t, file, "synthetic vault passphrase")
	h.global = []string{"--password-file", file}
	return file
}

func (h *profileHarness) ok(t *testing.T, args ...string) string {
	t.Helper()
	if h.run(args...) != 0 {
		t.Fatal(args, h.stderr.String())
	}
	return h.out.String()
}

func (h *profileHarness) fails(t *testing.T, message string, args ...string) {
	t.Helper()
	if h.run(args...) == 0 || !strings.Contains(h.stderr.String(), message) || h.out.Len() != 0 {
		t.Fatalf("%q: want error with %q, got %q and output %q", args, message, h.stderr.String(), h.out.String())
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	content := map[string]string{}
	for _, name := range []string{"meta.json", "vault.age", "identity.age"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err == nil {
			content[name] = string(b)
		}
	}
	return content
}

func TestProfileChoiceFollowsPrecedence(t *testing.T) {
	h := profileSetup(t)
	expect := func(name, source string, args ...string) {
		t.Helper()
		if got := h.ok(t, append(args, "get", ".where")...); got != name+"\n" {
			t.Fatalf("%q opened %q instead of %q", args, got, name)
		}
		if got := h.ok(t, append(args, "profile", "current")...); got != name+"\t"+source+"\n" {
			t.Fatalf("wrong current profile: %q", got)
		}
	}
	expect("default", noChoice)
	inHome := filepath.Join(h.home, profileFile)
	write(t, inHome, "other\n")
	expect("other", inHome)
	inProject := filepath.Join(h.project, profileFile)
	write(t, inProject, "utremi\n")
	expect("utremi", inProject)
	nearest := filepath.Join(h.project, "inside", profileFile)
	write(t, nearest, "default")
	expect("default", nearest)
	t.Setenv("WKB_PROFILE", "utremi")
	expect("utremi", profileVariable)
	expect("other", "--profile", "--profile", "other")
	expect("default", "--profile", "--profile", "default")
	if got := h.ok(t, "--dir", h.stores["other"].Dir, "get", ".where"); got != "other\n" {
		t.Fatal("--dir did not win:", got)
	}
	h.fails(t, "not both", "--dir", h.stores["other"].Dir, "--profile", "other", "get", ".where")
	h.fails(t, "outside profiles", "--dir", h.stores["other"].Dir, "profile", "current")
}

func TestProfileFileIsNotReadAboveHome(t *testing.T) {
	h := profileSetup(t)
	home := filepath.Join(h.home, "project")
	if err := os.Rename(filepath.Join(h.home, ".config"), filepath.Join(home, ".config")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(h.home, profileFile), "utremi")
	t.Setenv("HOME", home)
	if got := h.ok(t, "get", ".where"); got != "default\n" {
		t.Fatal("read a profile file above the home folder:", got)
	}
}

func TestProfileOfALinkedFolderIsTheOneOfItsRealPlace(t *testing.T) {
	h := profileSetup(t)
	write(t, filepath.Join(h.project, profileFile), "utremi")
	elsewhere := filepath.Join(h.home, "elsewhere")
	if err := os.Mkdir(elsewhere, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(elsewhere, profileFile), "other")
	link := filepath.Join(elsewhere, "link")
	if err := os.Symlink(filepath.Join(h.project, "inside"), link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(link)
	if got := h.ok(t, "get", ".where"); got != "utremi\n" {
		t.Fatal("the same folder opened another vault through a link:", got)
	}
}

func TestMissingProfileNeverFallsBack(t *testing.T) {
	h := profileSetup(t)
	before := files(t, h.config)
	h.app.Serve = func(*vault.Store, ui.Options) error { t.Fatal("UI opened"); return nil }
	commands := [][]string{{"list"}, {"get", ".where"}, {"set", ".new", "--stdin"}, {"unset", ".where", "--yes"}, {"doctor"}, {"path"}, {"ui"}, {"identity"}, {"seal", "--stdin"}, {"seal", "--stdin", "--to", h.stores["other"].Identity()}, {"unlock"}, {"lock"}, {"profile", "current"}, {"profile", "move", ".where", "--to", "default", "--yes"}}
	check := func(source string, args ...string) {
		t.Helper()
		for _, command := range commands {
			h.app.In = strings.NewReader("SYNTHETIC")
			h.fails(t, "profile absent (from "+source+") does not exist; create it with wkb profile create absent", append(args, command...)...)
		}
	}
	check("--profile", "--profile", "absent")
	file := filepath.Join(h.project, profileFile)
	write(t, file, "absent\n")
	check(file)
	t.Setenv("WKB_PROFILE", "absent")
	check("WKB_PROFILE")
	if h.run("profile", "list") == 0 || !strings.Contains(h.out.String(), "  utremi\n") || strings.Contains(h.out.String(), "*") {
		t.Fatal("list must show names and still report the missing profile", h.out.String())
	}
	if !maps.Equal(before, files(t, h.config)) {
		t.Fatal("default vault changed")
	}
	if _, err := os.Lstat(filepath.Join(h.config, "profiles", "absent")); !os.IsNotExist(err) {
		t.Fatal("a missing profile was created implicitly")
	}
	h.usePassphrase(t)
	for _, command := range [][]string{{"version"}, {"help"}, {"profile", "create", "absent"}, {"doctor"}} {
		h.ok(t, command...)
	}
}

func TestInvalidProfileNamesNeverBecomePaths(t *testing.T) {
	h := profileSetup(t)
	snapshot := func() []string {
		found := []string{}
		_ = filepath.WalkDir(h.home, func(path string, _ os.DirEntry, _ error) error { found = append(found, path); return nil })
		return found
	}
	before := snapshot()
	for _, name := range []string{"", ".", "..", "../other", "profiles/utremi", "/tmp/SYNTHETIC", "Utremi", "ut remi", "utremi\n", "utremi\x00", "útremi", "a_b", "a.b", strings.Repeat("a", 33)} {
		if !strings.Contains(name, "\x00") {
			t.Setenv("WKB_PROFILE", name)
			h.fails(t, "invalid profile name from WKB_PROFILE", "list")
			os.Unsetenv("WKB_PROFILE")
		}
		h.fails(t, "invalid profile name", "--profile", name, "init")
		h.fails(t, "invalid profile name", "profile", "create", name)
		if name != "" {
			h.fails(t, "invalid profile name", "profile", "move", ".where", "--to", name, "--yes")
		}
		if strings.Contains(h.stderr.String(), "SYNTHETIC") {
			t.Fatal("rejected name was echoed")
		}
	}
	h.fails(t, "wkb profile create -- -a", "--profile", "-a", "list")
	h.fails(t, "not from --profile", "--profile", "other", "profile", "create", "fresh")
	h.fails(t, "default is the vault outside profiles", "profile", "create", "default")
	if !reflect.DeepEqual(before, snapshot()) {
		t.Fatal("an invalid name created files")
	}
	h.usePassphrase(t)
	h.ok(t, "profile", "create", strings.Repeat("a", 32))
}

func TestProfileFileMustBeSmallRegularAndNotALink(t *testing.T) {
	h := profileSetup(t)
	file := filepath.Join(h.project, profileFile)
	target := filepath.Join(h.home, "target")
	write(t, target, "utremi")
	for name, test := range map[string]struct {
		create  func() error
		message string
	}{
		"link":          {func() error { return os.Symlink(target, file) }, "not a link"},
		"dangling link": {func() error { return os.Symlink(target+"-missing", file) }, "not a link"},
		"directory":     {func() error { return os.Mkdir(file, 0700) }, "must be a regular file"},
		"pipe":          {func() error { return syscall.Mkfifo(file, 0600) }, "must be a regular file"},
		"oversized":     {func() error { return os.WriteFile(file, []byte("utremi"+strings.Repeat("\n", 59)), 0600) }, "at most 64 bytes"},
		"empty":         {func() error { return os.WriteFile(file, nil, 0600) }, "invalid profile name from " + file},
		"two lines":     {func() error { return os.WriteFile(file, []byte("utremi\nother\n"), 0600) }, "invalid profile name from " + file},
		"traversal":     {func() error { return os.WriteFile(file, []byte("../SYNTHETIC\n"), 0600) }, "invalid profile name from " + file},
	} {
		t.Run(name, func(t *testing.T) {
			if err := test.create(); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(file)
			h.fails(t, test.message, "list")
			if strings.Contains(h.stderr.String(), "SYNTHETIC") {
				t.Fatal("content of the file was echoed")
			}
			if got := h.ok(t, "--profile", "other", "get", ".where"); got != "other\n" {
				t.Fatal("an explicit profile must not depend on the file")
			}
		})
	}
	write(t, file, "utremi\r\n")
	if got := h.ok(t, "get", ".where"); got != "utremi\n" {
		t.Fatal("line ending changed the profile:", got)
	}
}

func TestLinkedProfileDirectoriesAreRefused(t *testing.T) {
	h := profileSetup(t)
	profiles := filepath.Join(h.config, "profiles")
	if err := os.Symlink(filepath.Join(profiles, "other"), filepath.Join(profiles, "linked")); err != nil {
		t.Fatal(err)
	}
	h.fails(t, "not links", "--profile", "linked", "list")
	if strings.Contains(h.ok(t, "profile", "list"), "linked") {
		t.Fatal("linked profile listed")
	}
	outside := filepath.Join(h.home, "outside")
	if err := os.Rename(profiles, outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, profiles); err != nil {
		t.Fatal(err)
	}
	h.fails(t, "not links", "--profile", "utremi", "list")
	h.fails(t, "not links", "profile", "create", "escaped")
	h.fails(t, "not links", "profile", "list")
	if h.ok(t, "get", ".where") != "default\n" {
		t.Fatal("default vault must not depend on the profiles folder")
	}
	if err := os.Remove(profiles); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(outside, profiles); err != nil {
		t.Fatal(err)
	}
	h.ok(t, "--profile", "utremi", "list")
	if err := os.Rename(h.config, outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, h.config); err != nil {
		t.Fatal(err)
	}
	h.fails(t, "not links", "--profile", "utremi", "list")
}

func TestProfilesAreSeparateAndDefaultStaysUntouched(t *testing.T) {
	h := profileSetup(t)
	before := files(t, h.config)
	h.usePassphrase(t)
	h.ok(t, "profile", "create", "fresh")
	fresh := filepath.Join(h.config, "profiles", "fresh")
	h.unlocked(t, fresh)
	for _, dir := range []string{fresh, filepath.Dir(fresh)} {
		if info, err := os.Lstat(dir); err != nil || info.Mode().Perm() != 0700 {
			t.Fatal("profile directories must be private", err)
		}
	}
	h.fails(t, "already exists", "profile", "create", "fresh")
	h.app.In = strings.NewReader("SYNTHETIC-PROFILE-SECRET")
	h.ok(t, "--profile", "fresh", "set", ".only.here", "--stdin")
	if got := h.ok(t, "--profile", "fresh", "list"); got != ".only.here\tstring\tsecret\n" {
		t.Fatal(got)
	}
	if h.ok(t, "--profile", "fresh", "identity") == h.ok(t, "identity") {
		t.Fatal("profiles share an identity")
	}
	if got := h.ok(t, "--profile", "fresh", "path"); got != filepath.Join(fresh, "vault.age")+"\n" {
		t.Fatal(got)
	}
	if got := h.ok(t, "path"); got != filepath.Join(h.config, "vault.age")+"\n" {
		t.Fatal(got)
	}
	if !strings.Contains(h.ok(t, "--profile", "fresh", "doctor"), "Profile: fresh\n") || strings.Contains(h.ok(t, "doctor"), "Profile") {
		t.Fatal("doctor must name every profile but default")
	}
	if got := h.ok(t, "--profile", "fresh", "profile", "list"); got != "  default\n* fresh\n  other\n  utremi\n" {
		t.Fatal(got)
	}
	if got := h.ok(t, "profile", "list"); !strings.HasPrefix(got, "* default\n") {
		t.Fatal(got)
	}
	for _, args := range [][]string{{"get", ".absent"}, {"list", ".absent"}, {"require", ".absent"}, {"copy", ".absent"}, {"unset", ".absent", "--yes"}, {"classify", ".absent", "--public"}, {"exec", ".absent=ABSENT", "--", "true"}, {"share", ".absent", "--to", h.stores["other"].Identity()}, {"profile", "move", ".absent", "--to", "other", "--yes"}} {
		h.fails(t, "in profile fresh", append([]string{"--profile", "fresh"}, args...)...)
		if h.run(args...) == 0 || strings.Contains(h.stderr.String(), "in profile") {
			t.Fatal("default must keep its error:", h.stderr.String())
		}
	}
	if !maps.Equal(before, files(t, h.config)) {
		t.Fatal("default vault changed")
	}
}

func TestInitAndRestoreUseTheChosenProfile(t *testing.T) {
	h := profileSetup(t)
	before := files(t, h.config)
	password := h.usePassphrase(t)
	write(t, filepath.Join(h.project, profileFile), "fresh\n")
	if got := h.ok(t, "init"); !strings.Contains(got, "Profile fresh ready") || !strings.Contains(got, "wkb --profile fresh backup") {
		t.Fatal(got)
	}
	h.fails(t, "already exist", "init")
	recovery := filepath.Join(h.home, "recovery.wb")
	h.ok(t, "--profile", "utremi", "backup", "--out", recovery, "--backup-password-file", password)
	h.ok(t, "--profile", "restored", "restore", recovery, "--backup-password-file", password)
	if h.ok(t, "--profile", "restored", "get", ".where") != "utremi\n" {
		t.Fatal("restored the wrong vault")
	}
	if !maps.Equal(before, files(t, h.config)) {
		t.Fatal("default vault changed")
	}
}

func TestProfileWithoutADefaultVault(t *testing.T) {
	h := profileSetup(t)
	for name := range files(t, h.config) {
		if err := os.Remove(filepath.Join(h.config, name)); err != nil {
			t.Fatal(err)
		}
	}
	h.fails(t, "vault not initialized; run wkb --profile default init", "list")
	h.fails(t, "wkb --profile default init", "--profile", "utremi", "profile", "move", ".where", "--to", "default", "--yes")
	h.usePassphrase(t)
	h.ok(t, "init")
	h.ok(t, "list")
}

func TestProfileMove(t *testing.T) {
	h := profileSetup(t)
	h.put(t, "default", ".service.token", "SYNTHETIC-MOVED", true)
	h.put(t, "default", ".service.host", "example.invalid", false)
	before := h.entries(t, "default")
	h.fails(t, "confirmation requires a terminal", "profile", "move", ".service", "--to", "utremi")
	h.fails(t, "already in profile default", "profile", "move", ".service", "--to", "default", "--yes")
	h.fails(t, "create it with wkb profile create absent", "profile", "move", ".service", "--to", "absent", "--yes")
	h.fails(t, "usage", "profile", "move", ".service", "--yes")
	h.fails(t, "invalid path", "profile", "move", ".", "--to", "utremi", "--yes")
	h.fails(t, "use --replace", "profile", "move", ".where", "--to", "utremi", "--yes")
	if !reflect.DeepEqual(before, h.entries(t, "default")) || len(h.entries(t, "utremi")) != 1 {
		t.Fatal("refused move changed a vault")
	}
	if got := h.ok(t, "profile", "move", "service", "--to", "utremi", "--yes"); got != "Moved 2 values from profile default to utremi\n" {
		t.Fatal(got)
	}
	moved := h.entries(t, "utremi")
	for _, p := range []string{".service.token", ".service.host"} {
		if !reflect.DeepEqual(moved[p], before[p]) {
			t.Fatal("move changed a value or its classification")
		}
	}
	if len(h.entries(t, "default")) != 1 {
		t.Fatal("source kept moved values")
	}
	// From the profile of the folder, back to default, which can be named.
	write(t, filepath.Join(h.project, profileFile), "utremi")
	h.ok(t, "profile", "move", ".service", "--to", "default", "--yes")
	h.ok(t, "profile", "move", ".where", "--to", "default", "--yes", "--replace")
	if got := h.entries(t, "default"); len(got) != 3 || vault.Display(got[".where"].Value) != "utremi" || len(h.entries(t, "utremi")) != 0 {
		t.Fatal("move back or replacement failed")
	}
}

func TestUIOpensTheChosenProfile(t *testing.T) {
	h := profileSetup(t)
	write(t, filepath.Join(h.project, profileFile), "utremi")
	for _, test := range []struct{ args, want, label string }{{"", "utremi", "utremi"}, {"other", "other", "other"}, {"default", "default", ""}} {
		served := false
		h.app.Serve = func(s *vault.Store, options ui.Options) error {
			served = true
			d, err := s.View()
			if err != nil || vault.Display(d.Entries[".where"].Value) != test.want || options.Profile != test.label {
				t.Fatal("UI opened another vault or shows another name", options.Profile)
			}
			return nil
		}
		args := []string{"ui", "--no-open"}
		if test.args != "" {
			args = append([]string{"--profile", test.args}, args...)
		}
		h.ok(t, args...)
		if !served {
			t.Fatal("UI not served")
		}
	}
}

func TestUnlockAndLockWorkPerProfile(t *testing.T) {
	h := profileSetup(t)
	session := &testutil.Session{}
	h.app.Session = session
	for _, name := range []string{"first", "second"} {
		dir := filepath.Join(h.config, "profiles", name)
		s, err := vault.Init(dir, h.app.Ring, vault.InitOptions{UsePassword: true, Password: "synthetic passphrase " + name})
		if err != nil {
			t.Fatal(err)
		}
		h.stores[name] = s
		h.put(t, name, ".where", name, false)
		// What the human's wkb unlock does after reading the passphrase.
		if err := s.Unlock(session, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	h.ok(t, "--profile", "first", "profile", "move", ".where", "--to", "second", "--yes", "--replace")
	h.ok(t, "--profile", "first", "lock")
	if h.run("--profile", "first", "list") == 0 {
		t.Fatal("locked profile opened")
	}
	if runtime.GOOS == "linux" && !strings.Contains(h.stderr.String(), "wkb --profile first unlock") {
		t.Fatal("error does not unlock the right profile:", h.stderr.String())
	}
	if h.ok(t, "--profile", "second", "get", ".where") != "first\n" {
		t.Fatal("locking a profile changed another one")
	}
}
