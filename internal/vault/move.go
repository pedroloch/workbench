package vault

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
)

// Move transfers p and its children to another vault and returns how many
// values moved. Every value is in at least one of the two vaults at any moment.
// With replace, destination values at the same paths are overwritten; the
// others are kept.
func Move(from, to *Store, p string, replace bool) (int, error) {
	return move(from, to, p, replace, (*Store).View)
}

// The source stays locked from its reading to its update, so no concurrent
// change can be removed without having been copied.
func move(from, to *Store, p string, replace bool, readBack func(*Store) (Document, error)) (int, error) {
	moved := map[string]Entry{}
	writing, verified := false, false
	err := from.Update(func(source *Document) error {
		for key, e := range source.Entries {
			if Contains(p, key) {
				moved[key] = e
				delete(source.Entries, key)
			}
		}
		if len(moved) == 0 {
			return NotFound("path not found")
		}
		// Refuse what the source could not save later, before writing a copy.
		if err := source.Validate(); err != nil {
			return fmt.Errorf("nothing was moved; the source would be invalid: %w", err)
		}
		if err := to.Update(func(destination *Document) error {
			for key := range destination.Entries {
				if Contains(p, key) && !replace {
					return errors.New("nothing was moved; the destination already has this path; use --replace to overwrite it")
				}
			}
			maps.Copy(destination.Entries, moved)
			if err := destination.Validate(); err != nil {
				return fmt.Errorf("nothing was moved; the destination would be invalid: %w", err)
			}
			writing = true
			return nil
		}); err != nil {
			return err
		}
		stored, err := readBack(to)
		if err != nil {
			return err
		}
		for key, e := range moved {
			copied, ok := stored.Entries[key]
			if !ok || copied.Secret != e.Secret || !bytes.Equal(copied.Value, e.Value) {
				return errors.New("the destination did not keep the same values")
			}
		}
		verified = true
		return nil
	})
	switch {
	case err == nil:
		return len(moved), nil
	case verified:
		return 0, fmt.Errorf("the values are in the destination, but the source could not be updated and may still have them: %w", err)
	case writing:
		return 0, fmt.Errorf("the source is unchanged, but the destination may have a copy: %w", err)
	default:
		return 0, err
	}
}
