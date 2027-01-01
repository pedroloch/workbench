package app

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/pedroloch/workbench/internal/vault"
	"golang.org/x/sys/unix"
)

const (
	defaultProfile  = "default"
	profileVariable = "WKB_PROFILE"
	profileFile     = ".wkb-profile"
	noChoice        = "no profile chosen"
	profileUsage    = "usage: profile list, profile current, profile create NAME [--password], or profile move PATH --to NAME [--yes] [--replace]"
)

var profilePattern = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// selection is the vault a command works on and where that choice came from.
// Only --dir leaves the profile empty.
type selection struct {
	profile string
	source  string
	dir     string
}

// label is the profile to show, empty when there is nothing to tell apart.
func (s selection) label() string {
	if s.profile == defaultProfile {
		return ""
	}
	return s.profile
}

// command spells a command for a terminal that may be in another folder, where
// even default has to be named.
func (s selection) command(rest string) string {
	if s.profile == "" {
		return "wkb " + rest
	}
	return "wkb --profile " + s.profile + " " + rest
}

func (s selection) exists() error {
	if s.profile == "" || vault.Exists(s.dir) {
		return nil
	}
	if s.profile == defaultProfile {
		return errors.New("vault not initialized; run " + s.command("init"))
	}
	name := s.profile
	if strings.HasPrefix(name, "-") {
		name = "-- " + name
	}
	return fmt.Errorf("profile %s (from %s) does not exist; create it with wkb profile create %s", s.profile, s.source, name)
}

// choose finds the profile without requiring that it exists: init creates it.
// The values it rejects are never echoed.
func (a *App) choose(flag string, flagged bool) error {
	name, source := flag, "--profile"
	if !flagged {
		var set bool
		name, set = os.LookupEnv(profileVariable)
		source = profileVariable
		if !set {
			var err error
			if name, source, err = a.profileFromFolder(); err != nil {
				return err
			}
		}
	}
	chosen, err := a.named(name, source)
	if err != nil {
		return err
	}
	a.selection = chosen
	return nil
}

func (a *App) named(name, source string) (selection, error) {
	if !profilePattern.MatchString(name) {
		return selection{}, fmt.Errorf("invalid profile name from %s; use 1 to 32 lower-case letters, digits or hyphens", source)
	}
	if name == defaultProfile {
		return selection{name, source, a.config}, nil
	}
	profiles := filepath.Join(a.config, "profiles")
	for _, dir := range []string{a.config, profiles} {
		if err := vault.PrivateDirectory(dir); err != nil {
			return selection{}, err
		}
	}
	return selection{name, source, filepath.Join(profiles, name)}, nil
}

// profileFromFolder looks in the current folder and its parents, and no further
// than the home folder. It uses the real path, so a folder has one answer.
func (a *App) profileFromFolder() (string, string, error) {
	dir, err := os.Getwd()
	if err == nil {
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return "", "", errors.New("cannot read the current folder to choose a profile; use --profile NAME")
	}
	home, _ := os.Stat(a.home)
	for {
		file := filepath.Join(dir, profileFile)
		name, err := readProfileFile(file)
		if err == nil {
			return name, file, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", "", err
		}
		info, err := os.Stat(dir)
		parent := filepath.Dir(dir)
		if parent == dir || err == nil && home != nil && os.SameFile(info, home) {
			return defaultProfile, noChoice, nil
		}
		dir = parent
	}
}

func readProfileFile(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("cannot open %s; it must be a readable regular file, not a link", path)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s must be a regular file", path)
	}
	// A shared parent such as /tmp could hold a file from someone else.
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return "", fmt.Errorf("%s must belong to the current user", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, 65))
	if err != nil || len(b) > 64 {
		return "", fmt.Errorf("%s must have at most 64 bytes, with only a profile name", path)
	}
	return strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r"), nil
}

func (a *App) profiles(args []string, flag string, flagged bool) error {
	if len(args) == 0 {
		return errors.New(profileUsage)
	}
	command, args := args[0], args[1:]
	if command == "create" {
		if flagged {
			return errors.New("profile create takes the name as its argument, not from --profile")
		}
		return a.createProfile(args)
	}
	if command != "list" && command != "current" && command != "move" {
		return errors.New(profileUsage)
	}
	if err := a.choose(flag, flagged); err != nil {
		return err
	}
	if command == "move" {
		return a.moveToProfile(args)
	}
	if len(args) != 0 {
		return errors.New(profileUsage)
	}
	if command == "list" {
		return a.listProfiles()
	}
	if a.label() != "" {
		if err := a.exists(); err != nil {
			return err
		}
	}
	fmt.Fprintf(a.Out, "%s\t%s\n", a.profile, a.source)
	return nil
}

func (a *App) listProfiles() error {
	profiles := filepath.Join(a.config, "profiles")
	if err := vault.PrivateDirectory(profiles); err != nil {
		return err
	}
	entries, err := os.ReadDir(profiles)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("cannot list profiles")
	}
	names := []string{defaultProfile}
	for _, entry := range entries {
		name := entry.Name()
		if name != defaultProfile && entry.IsDir() && profilePattern.MatchString(name) && vault.Exists(filepath.Join(profiles, name)) {
			names = append(names, name)
		}
	}
	for _, name := range names {
		mark := " "
		if name == a.profile {
			mark = "*"
		}
		fmt.Fprintln(a.Out, mark, name)
	}
	if a.label() == "" {
		return nil
	}
	return a.exists()
}

func (a *App) createProfile(args []string) error {
	f := flags("profile create")
	password := f.Bool("password", false, "protect identity with a passphrase")
	pos, err := parse(f, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: profile create NAME [--password]")
	}
	a.selection, err = a.named(pos[0], "profile create")
	if err != nil {
		return err
	}
	if a.label() == "" {
		return errors.New("default is the vault outside profiles; create it with wkb --profile default init")
	}
	if vault.Exists(a.dir) {
		return fmt.Errorf("profile %s already exists", a.profile)
	}
	options := []string{}
	if *password {
		options = append(options, "--password")
	}
	return a.initialize("init", options)
}

func (a *App) moveToProfile(args []string) error {
	f := flags("profile move")
	to := f.String("to", "", "destination profile")
	yes := f.Bool("yes", false, "confirm the move")
	replace := f.Bool("replace", false, "confirm replacement in the destination")
	pos, err := parse(f, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || *to == "" {
		return errors.New("usage: profile move PATH --to NAME [--yes] [--replace]")
	}
	p, err := vault.Path(pos[0], false)
	if err != nil {
		return err
	}
	destination := *a
	destination.selection, err = a.named(*to, "--to")
	if err != nil {
		return err
	}
	if destination.profile == a.profile {
		return fmt.Errorf("the path is already in profile %s; choose another one with --to", a.profile)
	}
	if err := destination.exists(); err != nil {
		return err
	}
	source, err := a.open(a.Session)
	if err != nil {
		return err
	}
	d, err := source.View()
	if err != nil {
		return err
	}
	if len(d.List(p)) == 0 {
		return vault.NotFound("path not found")
	}
	target, err := destination.open(a.Session)
	if err != nil {
		return fmt.Errorf("profile %s: %w", destination.profile, err)
	}
	if !*yes {
		question := fmt.Sprintf("Move %s and its children from profile %s to %s", p, a.profile, destination.profile)
		if *replace {
			question += ", overwriting the same paths there"
		}
		confirmed, err := a.confirm(question + "?")
		if err != nil {
			return err
		}
		if !confirmed {
			return errors.New("cancelled")
		}
	}
	count, err := vault.Move(source, target, p, *replace)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Out, "Moved %d values from profile %s to %s\n", count, a.profile, destination.profile)
	return nil
}
