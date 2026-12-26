//go:build !linux

package operatorauth

import "os"

func lockAnchor(string) (*os.File, error) { return nil, ErrState }
