package tempfile

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Creator maintains the state of a pseudo-random number generator
// used to create temp files.
type Creator struct {
	mu   sync.Mutex
	idum uint32 // Pseudo-random number generator state.
}

// NewCreator returns a new Creator, for creating temp files.
func NewCreator() *Creator {
	return &Creator{idum: uint32(time.Now().UnixNano())}
}

// Fast "quick and dirty" linear congruential (pseudo-random) number
// generator from Numerical Recipes. Excerpt here:
// https://www.unf.edu/~cwinton/html/cop4300/s09/class.notes/LCGinfo.pdf
// This is the same algorithm as used in the old ioutil.TempFile go standard
// library function.
func (c *Creator) ranqd1() string {
	c.mu.Lock()
	c.idum = c.idum*1664525 + 1013904223
	r := c.idum
	c.mu.Unlock()
	return strconv.Itoa(int(1e9 + r%1e9))[1:]
}

const flags = os.O_RDWR | os.O_CREATE | os.O_EXCL

const mode = 0664

var errNoTempfile = errors.New("failed to create a temp file")

// Suffix is appended to the names of files that are still being written.
// Such files are renamed to their final name (without the suffix) once
// they are complete, so a crash never leaves a partially written file
// under a name that looks like a valid cache entry.
const Suffix = ".tmp"

// Create attempts to create a file whose name is of the form
// <base>-<randomstring>[.v1].tmp, where ".v1" is only present if `legacy`
// is true. The caller is expected to rename the file to FinalName(f.Name())
// once it has been written. Create guarantees that no file with the
// final name existed when the tempfile was created. The *os.File is
// returned along with the random string, and an error if something
// went wrong.
func (c *Creator) Create(base string, legacy bool) (*os.File, string, error) {
	var err error
	var f *os.File
	var name string
	var random string

	for i := 0; i < 10000; i++ {
		random = c.ranqd1()
		if legacy {
			name = base + "-" + random + ".v1"
		} else {
			name = base + "-" + random
		}

		f, err = os.OpenFile(name+Suffix, flags, mode)
		if os.IsExist(err) {
			// Tempfile collision. Try again.
			continue
		}
		if err != nil {
			// Unexpected error.
			return nil, "", fmt.Errorf("unexpected error opening temp file: %w", err)
		}

		// We hold the only tempfile for this name, so nobody else can
		// create the final file from now on. But a file with the final
		// name might already have been committed earlier.
		_, err = os.Lstat(name)
		if err == nil {
			_ = f.Close()
			_ = os.Remove(name + Suffix)
			continue
		}
		if !os.IsNotExist(err) {
			_ = f.Close()
			_ = os.Remove(name + Suffix)
			return nil, "", fmt.Errorf("unexpected error checking for file %q: %w", name, err)
		}

		return f, random, nil
	}

	return nil, "", errNoTempfile
}

// FinalName returns the name that a tempfile created by Create should be
// renamed to once it is complete.
func FinalName(tempfileName string) string {
	return strings.TrimSuffix(tempfileName, Suffix)
}
