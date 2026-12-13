package wire

import "fmt"

// Standard basE91 alphabet: 91 printable ASCII characters (0x21..0x7E excluding '-', '\'', '\\').
// Contains no CR, LF, NUL, space, DEL, or Telnet IAC (0xFF), making it 100% safe over LinBPQ Telnet/CMDPORT.
const base91Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789!#$%&()*+,./:;<=>?@[]^_`{|}~\""

var base91DecodeTable [256]int8

func init() {
	for i := range base91DecodeTable {
		base91DecodeTable[i] = -1
	}
	for i := 0; i < len(base91Alphabet); i++ {
		base91DecodeTable[base91Alphabet[i]] = int8(i)
	}
}

// Base91Encode encodes binary bytes to ASCII with ~22.9% overhead.
func Base91Encode(src []byte) []byte {
	out := make([]byte, 0, (len(src)*16)/13+2)
	var b uint32
	var n uint
	for _, c := range src {
		b |= uint32(c) << n
		n += 8
		if n > 13 {
			v := b & 8191
			if v > 88 {
				b >>= 13
				n -= 13
			} else {
				v = b & 16383
				b >>= 14
				n -= 14
			}
			out = append(out, base91Alphabet[v%91], base91Alphabet[v/91])
		}
	}
	if n > 0 {
		out = append(out, base91Alphabet[b%91])
		if n > 7 || b > 90 {
			out = append(out, base91Alphabet[b/91])
		}
	}
	return out
}

// Base91Decode decodes a Base91-encoded ASCII slice back to raw bytes.
func Base91Decode(src []byte) ([]byte, error) {
	out := make([]byte, 0, (len(src)*13)/16+1)
	var b uint32
	var n uint
	v := -1
	for _, c := range src {
		d := base91DecodeTable[c]
		if d < 0 {
			return nil, fmt.Errorf("invalid base91 byte 0x%02x", c)
		}
		if v < 0 {
			v = int(d)
		} else {
			v += int(d) * 91
			b |= uint32(v) << n
			if (v & 8191) > 88 {
				n += 13
			} else {
				n += 14
			}
			for n >= 8 {
				out = append(out, byte(b&0xff))
				b >>= 8
				n -= 8
			}
			v = -1
		}
	}
	if v >= 0 {
		out = append(out, byte((b|uint32(v)<<n)&0xff))
	}
	return out, nil
}
