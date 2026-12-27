package darwin

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"unicode/utf16"
)

const (
	binaryPlistMark    = binaryPlistPrefix + "00"
	binaryPlistTrailer = 32
	// Both limits are more than any settings file of a new home needs. A small file can name
	// the same list many times in each list, so its depth alone does not limit the work.
	binaryPlistDepth = 8
	binaryPlistWork  = 64 << 10
)

// The kinds of a value are the upper half of its first byte.
const (
	binaryFalse, binaryTrue = 0x08, 0x09

	binaryInteger = 0x1
	binaryASCII   = 0x5
	binaryUTF16   = 0x6
	binaryArray   = 0xA
	binaryDict    = 0xD
)

// parsePlist decodes a settings file of macOS in either of its two forms. It is for the
// templates: the text form can hold more than what this returns.
func parsePlist(data []byte) (map[string]any, error) {
	if bytes.HasPrefix(data, []byte(binaryPlistPrefix)) {
		return parseBinaryPlist(data)
	}
	return parsePlistXML(data)
}

// binaryPlist is a property list in the binary form. offsets are the places of its values.
// work is how many values and bytes may still be read, and used are the bytes that were.
type binaryPlist struct {
	data    []byte
	used    []bool
	offsets []int
	refSize int
	work    int
}

// parseBinaryPlist decodes a list with keys. It knows texts, integers of up to 64 bits,
// booleans, arrays and lists with keys, and gives the same Go values as parsePlistXML. Every
// other kind is an error, and so are bytes that belong to no value of the list, except for a
// boolean.
func parseBinaryPlist(data []byte) (map[string]any, error) {
	end := len(data) - binaryPlistTrailer
	if !bytes.HasPrefix(data, []byte(binaryPlistMark)) || end < len(binaryPlistMark) {
		return nil, fmt.Errorf("%w: no binary plist", ErrInvalidPlist)
	}
	trailer := data[end:]
	offsetSize, refSize := int(trailer[6]), int(trailer[7])
	count, top, table := binary.BigEndian.Uint64(trailer[8:]), binary.BigEndian.Uint64(trailer[16:]), binary.BigEndian.Uint64(trailer[24:])
	if offsetSize < 1 || offsetSize > 8 || refSize < 1 || refSize > 8 || count > uint64(end) || top >= count ||
		table < uint64(len(binaryPlistMark)) || table > uint64(end) || count*uint64(offsetSize) != uint64(end)-table ||
		!bytes.Equal(trailer[:6], make([]byte, 6)) {
		return nil, fmt.Errorf("%w: the end of the binary plist does not fit", ErrInvalidPlist)
	}
	p := &binaryPlist{data: data[:table], used: make([]bool, table), refSize: refSize, work: binaryPlistWork}
	for i := range int(count) { //nolint:gosec // not more than the length of data
		at := number(data[int(table)+i*offsetSize:][:offsetSize]) //nolint:gosec // checked above
		if at >= table {
			return nil, fmt.Errorf("%w: a value is outside of the binary plist", ErrInvalidPlist)
		}
		p.offsets = append(p.offsets, int(at)) //nolint:gosec // checked above
	}
	v, err := p.value(top, binaryPlistDepth)
	if err != nil {
		return nil, err
	}
	dict, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: top-level plist value is %T, want dict", ErrInvalidPlist, v)
	}
	// macOS 26.5.2 left a yes and a no in the shortcuts of a new home that no list names.
	for _, at := range p.offsets {
		p.used[at] = p.used[at] || data[at] == binaryFalse || data[at] == binaryTrue
	}
	if slices.Contains(p.used[len(binaryPlistMark):], false) {
		return nil, fmt.Errorf("%w: the binary plist has bytes that belong to no value", ErrInvalidPlist)
	}
	return dict, nil
}

// number reads up to 8 bytes, the highest first.
func number(b []byte) uint64 {
	var n uint64
	for _, c := range b {
		n = n<<8 | uint64(c)
	}
	return n
}

func (p *binaryPlist) value(index uint64, depth int) (any, error) {
	if index >= uint64(len(p.offsets)) || depth == 0 || p.work <= 0 {
		return nil, fmt.Errorf("%w: a value of the binary plist is missing or too deep, or there are too many", ErrInvalidPlist)
	}
	p.work--
	at := p.offsets[index]
	p.used[at] = true
	mark := p.data[at]
	switch mark {
	case binaryFalse:
		return false, nil
	case binaryTrue:
		return true, nil
	}
	if mark>>4 == binaryInteger {
		b, _, err := p.bytes(at+1, 1<<(mark&0xF), 1)
		if err != nil {
			return nil, err
		}
		n := number(b)
		if len(b) > 8 || len(b) < 8 && n > math.MaxInt64 {
			return nil, fmt.Errorf("%w: an integer of the binary plist is too long", ErrInvalidPlist)
		}
		return int64(n), nil //nolint:gosec // eight bytes are a number with a sign
	}
	count, start, err := p.count(at)
	if err != nil {
		return nil, err
	}
	switch mark >> 4 {
	case binaryASCII:
		b, _, err := p.bytes(start, count, 1)
		return string(b), err
	case binaryUTF16:
		b, _, err := p.bytes(start, count, 2)
		units := make([]uint16, len(b)/2)
		for i := range units {
			units[i] = binary.BigEndian.Uint16(b[2*i:])
		}
		return string(utf16.Decode(units)), err
	case binaryArray:
		return p.values(start, count, depth)
	case binaryDict:
		return p.dict(start, count, depth)
	}
	return nil, fmt.Errorf("%w: the binary plist has a value of the kind %#x", ErrInvalidPlist, mark)
}

// count reads how many parts the value at has, and where they start. A count of 15 or more
// stands in an integer of its own.
func (p *binaryPlist) count(at int) (count uint64, start int, err error) {
	count, start = uint64(p.data[at]&0xF), at+1
	if count != 0xF {
		return count, start, nil
	}
	mark, start, err := p.bytes(start, 1, 1)
	if err != nil || mark[0]>>4 != binaryInteger || mark[0]&0xF > 3 {
		return 0, 0, fmt.Errorf("%w: a length of the binary plist is wrong", ErrInvalidPlist)
	}
	b, start, err := p.bytes(start, 1<<(mark[0]&0xF), 1)
	return number(b), start, err
}

// bytes returns count parts of size bytes each, and where the next one starts.
func (p *binaryPlist) bytes(start int, count uint64, size int) (b []byte, next int, err error) {
	if left := min(len(p.data)-start, p.work); left < 0 || count > uint64(left)/uint64(size) { //nolint:gosec // both are positive
		return nil, 0, fmt.Errorf("%w: a value of the binary plist is cut off or too long", ErrInvalidPlist)
	}
	next = start + int(count)*size //nolint:gosec // not more than the length of the data
	p.work -= next - start
	for i := start; i < next; i++ {
		p.used[i] = true
	}
	return p.data[start:next], next, nil
}

func (p *binaryPlist) values(start int, count uint64, depth int) ([]any, error) {
	refs, _, err := p.bytes(start, count, p.refSize)
	if err != nil {
		return nil, err
	}
	var out []any
	for ; len(refs) > 0; refs = refs[p.refSize:] {
		v, err := p.value(number(refs[:p.refSize]), depth-1)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (p *binaryPlist) dict(start int, count uint64, depth int) (map[string]any, error) {
	keys, err := p.values(start, count, depth)
	if err != nil {
		return nil, err
	}
	values, err := p.values(start+len(keys)*p.refSize, count, depth)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(keys))
	for i, k := range keys {
		key, ok := k.(string)
		if _, twice := out[key]; !ok || twice {
			return nil, fmt.Errorf("%w: a key of the binary plist is no text or is there twice", ErrInvalidPlist)
		}
		out[key] = values[i]
	}
	return out, nil
}
