// Package xcodecas implements the LLVM compilation caching service, which
// Xcode (clang -fcompilation-caching-service-path) talks to over a unix
// socket, on top of a bazel-remote HTTP cache.
package xcodecas

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
)

// IDSize is the size of the CAS IDs this service hands out. Clients treat
// IDs as opaque bytes; they learn the size from the first Save.
const IDSize = sha256.Size

// The longest ID that LLVM clients accept.
const maxRefSize = 80

// CAS objects are stored as records: a header with the references of the
// object, followed by its data. The ID of an object is the SHA256 of its
// record, so bazel-remote can verify and compress it like any CAS blob.
//
//	magic "xcas" | version byte | uvarint(#refs) | {uvarint(len) ref}* | data
var recordMagic = []byte{'x', 'c', 'a', 's', 1}

var errBadRecord = errors.New("malformed CAS record")

// recordHeader returns the header of the record of an object with refs.
func recordHeader(refs [][]byte) ([]byte, error) {
	var buf bytes.Buffer
	buf.Write(recordMagic)
	buf.Write(binary.AppendUvarint(nil, uint64(len(refs))))
	for _, ref := range refs {
		if len(ref) == 0 || len(ref) > maxRefSize {
			return nil, fmt.Errorf("invalid reference of %d bytes", len(ref))
		}
		buf.Write(binary.AppendUvarint(nil, uint64(len(ref))))
		buf.Write(ref)
	}
	return buf.Bytes(), nil
}

// newRecordHasher returns a hash.Hash with the header already written, so
// that writing the data and calling Sum(nil) yields the object ID.
func newRecordHasher(header []byte) hash.Hash {
	h := sha256.New()
	h.Write(header)
	return h
}

// objectID returns the ID of an object with the given refs and data.
func objectID(header []byte, data []byte) []byte {
	h := newRecordHasher(header)
	h.Write(data)
	return h.Sum(nil)
}

// parseRecord splits a record into the references and data of an object.
func parseRecord(record []byte) (refs [][]byte, data []byte, err error) {
	if !bytes.HasPrefix(record, recordMagic) {
		return nil, nil, errBadRecord
	}
	r := bytes.NewReader(record[len(recordMagic):])

	numRefs, err := binary.ReadUvarint(r)
	if err != nil || numRefs > uint64(r.Len()) {
		return nil, nil, errBadRecord
	}
	refs = make([][]byte, 0, numRefs)
	for i := uint64(0); i < numRefs; i++ {
		n, err := binary.ReadUvarint(r)
		if err != nil || n == 0 || n > maxRefSize || n > uint64(r.Len()) {
			return nil, nil, errBadRecord
		}
		ref := make([]byte, n)
		if _, err := io.ReadFull(r, ref); err != nil {
			return nil, nil, errBadRecord
		}
		refs = append(refs, ref)
	}

	data = record[len(record)-r.Len():]
	return refs, data, nil
}
