package storefence

import (
	"errors"
	"os"
)

const Suffix = ".checkpoint-fence"

// CheckWriter is called before opening a writable store and again under its
// file lock, so an opener cannot cross a fence installed while it was waiting.
func CheckWriter(path string) error {
	_, err := os.Lstat(path + Suffix)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("store is fenced for checkpoint or investigation")
}
