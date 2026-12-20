package main

import (
	"crypto/aes"
	"encoding/binary"
	"errors"
)

// wrapKWP wraps plaintext under kek with AES Key Wrap with Padding (RFC 5649),
// the format OpenBao Transit expects for an imported key.
func wrapKWP(kek, plaintext []byte) ([]byte, error) {
	if len(plaintext) == 0 || uint64(len(plaintext)) > 0xFFFFFFFF {
		return nil, errors.New("plaintext length out of range")
	}
	block, err := aes.NewCipher(kek)
	if err != nil {
		return nil, err
	}
	var aiv [8]byte
	copy(aiv[:4], []byte{0xA6, 0x59, 0x59, 0xA6})
	binary.BigEndian.PutUint32(aiv[4:], uint32(len(plaintext)))

	padded := make([]byte, (len(plaintext)+7)/8*8)
	copy(padded, plaintext)

	if len(padded) == 8 {
		out := make([]byte, 16)
		copy(out, aiv[:])
		copy(out[8:], padded)
		block.Encrypt(out, out)
		return out, nil
	}

	n := len(padded) / 8
	a := aiv
	r := padded
	var buf [16]byte
	for j := 0; j < 6; j++ {
		for i := 0; i < n; i++ {
			copy(buf[:8], a[:])
			copy(buf[8:], r[i*8:(i+1)*8])
			block.Encrypt(buf[:], buf[:])
			t := uint64(n*j + i + 1)
			binary.BigEndian.PutUint64(a[:], binary.BigEndian.Uint64(buf[:8])^t)
			copy(r[i*8:(i+1)*8], buf[8:])
		}
	}
	out := make([]byte, 8+len(r))
	copy(out, a[:])
	copy(out[8:], r)
	return out, nil
}
