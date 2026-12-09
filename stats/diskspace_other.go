//go:build !unix

package stats

import "errors"

func diskSpace(path string) (free, total uint64, err error) {
	return 0, 0, errors.New("not supported")
}
