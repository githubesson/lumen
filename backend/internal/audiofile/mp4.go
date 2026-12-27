package audiofile

import (
	"bufio"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"math"
)

// mp4Media reads through the caller's whole-file hasher once. Only top-level
// mdat payloads count. Never return the hash of a prefix if a later box is
// malformed or incomplete. In that case only the whole file can be trusted.
func mp4Media(src io.Reader) (media, legacy string, err error) {
	r := bufio.NewReader(src)
	invalid := func() (string, string, error) {
		_, err := io.Copy(io.Discard, r)
		return "", "", err
	}
	head, err := r.Peek(11)
	if err != nil || string(head[4:8]) != "ftyp" {
		return invalid()
	}
	// The old tag.Sum recognizes only ftypM4A and stops after the first
	// 32-bit mdat box. Only a single such box covers the entire recording.
	compatible := string(head[8:11]) == "M4A"
	old := sha1.New()
	h := sha256.New()
	var header [8]byte
	var body io.LimitedReader
	buf := make([]byte, 32<<10)
	blocks := 0
	var total int64
	for {
		if _, err := io.ReadFull(r, header[:]); err == io.EOF {
			break
		} else if err != nil {
			if err == io.ErrUnexpectedEOF {
				return invalid()
			}
			return "", "", err
		}
		mdat := string(header[4:]) == "mdat"
		size := int64(binary.BigEndian.Uint32(header[:4]))
		toEnd := size == 0
		switch size {
		case 0: // extends to the end of the file
			compatible = false
			size = math.MaxInt64
		case 1: // 64-bit box length, including the extended header
			compatible = false
			if _, err := io.ReadFull(r, header[:]); err != nil {
				if err == io.EOF || err == io.ErrUnexpectedEOF {
					return invalid()
				}
				return "", "", err
			}
			large := binary.BigEndian.Uint64(header[:])
			if large < 16 || large > math.MaxInt64 {
				return invalid()
			}
			size = int64(large) - 8
		}
		if size < 8 {
			return invalid()
		}
		dst := io.Discard
		if mdat {
			blocks++
			dst = h
			if compatible && blocks == 1 {
				dst = io.MultiWriter(h, old)
			}
		}
		body = io.LimitedReader{R: r, N: size - 8}
		n, err := io.CopyBuffer(dst, &body, buf)
		if err != nil {
			return "", "", err
		}
		if !toEnd && body.N != 0 {
			return invalid()
		}
		if mdat {
			total += n
		}
		if toEnd {
			break
		}
	}
	if total == 0 {
		return "", "", nil
	}
	if compatible && blocks == 1 {
		legacy = hex.EncodeToString(old.Sum(nil))
	}
	return hex.EncodeToString(h.Sum(nil)), legacy, nil
}
