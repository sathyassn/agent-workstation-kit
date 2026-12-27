package darwin

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The files are from new homes and from the templates of macOS 26.5.2.
func TestABinarySettingsFileIsReadLikeAText(t *testing.T) {
	t.Parallel()
	roman := map[string]any{"smRoman": int64(0)}
	for name, tc := range map[string]struct {
		data string
		want map[string]any
	}{
		"settings": {
			"YnBsaXN0MDDTAQIDBAUGXxAdQXBwbGVNaW5pYXR1cml6ZU9uRG91YmxlQ2xpY2tfEBpBcHBsZUFudGlBbGlhc2luZ1RocmVzaG9sZFtBcHBsZUxvY2FsZQgQBFVlbl9VUwgPL0xYWVsAAAAAAAABAQAAAAAAAAAHAAAAAAAAAAAAAAAAAAAAYQ==",
			map[string]any{"AppleMiniaturizeOnDoubleClick": false, "AppleAntiAliasingThreshold": int64(4), "AppleLocale": "en_US"},
		},
		"note": {
			"YnBsaXN0MDDSAQIDBFtBcHBsZUxvY2FsZV8QD1NpZ19BcHBsZUxvY2FsZVVlbl9VU18QL0RpcmVjdG9yeVRvb2xzKDI1NzEpOiAyMDI2LTEyLTI1IDA5OjA0OjE3IChFU1QpCA0ZKzEAAAAAAAABAQAAAAAAAAAFAAAAAAAAAAAAAAAAAAAAYw==",
			map[string]any{"AppleLocale": "en_US", "Sig_AppleLocale": "DirectoryTools(2571): 2026-12-25 09:04:17 (EST)"},
		},
		"lists inside": {
			"YnBsaXN0MDDTAQIDBAcIXxAQQXBwbGVOdW1iZXJSZXNJRF5BcHBsZVRpbWVSZXNJRF5BcHBsZURhdGVSZXNJRNEFBldzbVJvbWFuEADRBQbRBQYIDyIxQENLTVAAAAAAAAABAQAAAAAAAAAJAAAAAAAAAAAAAAAAAAAAUw==",
			map[string]any{"AppleDateResID": roman, "AppleNumberResID": roman, "AppleTimeResID": roman},
		},
		"shortcuts": {
			"YnBsaXN0MDDRAQJfEBVVc2VyQXNzaWduYWJsZUhvdEtleXOkAwwPE9QEBQYHCAkKC15zeWJtb2xpY2hvdGtleVNrZXlXZW5hYmxlZFhtb2RpZmllchA8EDEIEgAQAADUBAUGBw0JDgsQQAnUBAUGBxAJChIQPQgSABgAANQEBQYHFAkOEhBBCQgLIygxQERMVVdZWl9oamt0dnd8hYcAAAAAAAABAQAAAAAAAAAWAAAAAAAAAAAAAAAAAAAAiA==",
			seenSettings("Library/Preferences/com.apple.universalaccess.plist"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			data, err := base64.StdEncoding.DecodeString(tc.data)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := parsePlist(data); err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("parsePlist = %#v, %v, want %#v", got, err, tc.want)
			}
			// A file that is cut off is an error, and no damaged one stops the program.
			for i := range data {
				if got, err := parsePlist(data[:i]); !errors.Is(err, ErrInvalidPlist) {
					t.Errorf("cut off at %d = %v, %v", i, got, err)
				}
				for _, bits := range []byte{0x01, 0x80, 0xFF} {
					other := append([]byte{}, data...)
					other[i] ^= bits
					if _, err := parsePlist(other); err != nil && !errors.Is(err, ErrInvalidPlist) {
						t.Errorf("byte %d changed: %v", i, err)
					}
				}
			}
		})
	}
}

// binaryFile puts values into a file with 4 bytes for an offset and 1 byte for a reference.
// change can damage the last 32 bytes.
func binaryFile(change func(end []byte), values ...string) []byte {
	out, table := []byte("bplist00"), []byte(nil)
	for _, v := range values {
		table = binary.BigEndian.AppendUint32(table, uint32(len(out))) //nolint:gosec // a small file of a test
		out = append(out, v...)
	}
	end := make([]byte, 32)
	end[6], end[7] = 4, 1
	binary.BigEndian.PutUint64(end[8:], uint64(len(values)))
	binary.BigEndian.PutUint64(end[24:], uint64(len(out)))
	if change != nil {
		change(end)
	}
	return append(append(out, table...), end...)
}

// The home of a person can hold any file. None of these stops the program or keeps it busy,
// and each is an error, so that the account stays.
func TestAHostileSettingsFileIsAnError(t *testing.T) {
	t.Parallel()
	const root, key = "\xd1\x01\x02", "\x51k"
	number := func(at int, n uint64) func([]byte) {
		return func(end []byte) { binary.BigEndian.PutUint64(end[at:], n) }
	}
	size := func(at int, n byte) func([]byte) { return func(end []byte) { end[at] = n } }
	// many is a list that names the value next 4000 times.
	many := func(next byte) string { return "\xaf\x11\x0f\xa0" + strings.Repeat(string([]byte{next}), 4000) }
	lists := func(n byte, list func(next byte) string) []string {
		out := []string{root, key}
		for i := range n {
			out = append(out, list(i+3))
		}
		return append(out, "\x08")
	}
	deep := lists(200, func(next byte) string { return "\xa1" + string([]byte{next}) })
	wide := lists(6, many) // with one more, the depth alone would stop it
	long := "\x5f\x11\x7f\xff" + strings.Repeat("x", 0x7fff)

	for name, data := range map[string][]byte{
		"nothing": nil, "only the mark": []byte("bplist00"), "only the end": make([]byte, 32),
		"no offsets":            binaryFile(size(6, 0), root, key, "\x08"),
		"offsets of 9 bytes":    binaryFile(size(6, 9), root, key, "\x08"),
		"no references":         binaryFile(size(7, 0), root, key, "\x08"),
		"references of 255":     binaryFile(size(7, 255), root, key, "\x08"),
		"more values than fit":  binaryFile(number(8, 4), root, key, "\x08"),
		"far too many values":   binaryFile(number(8, 1<<63), root, key, "\x08"),
		"all values":            binaryFile(number(8, math.MaxUint64), root, key, "\x08"),
		"the first is missing":  binaryFile(number(16, 3), root, key, "\x08"),
		"the table is outside":  binaryFile(number(24, 1<<40), root, key, "\x08"),
		"the table is the end":  binaryFile(number(24, math.MaxUint64), root, key, "\x08"),
		"offsets into nowhere":  binaryFile(size(6, 8), root, key, "\x08"),
		"a missing value":       binaryFile(nil, "\xd1\x01\x09", key),
		"a long text":           binaryFile(nil, root, key, "\x5f\x11\xff\xff"),
		"the longest text":      binaryFile(nil, root, key, "\x5f\x13\xff\xff\xff\xff\xff\xff\xff\xff"),
		"the longest other one": binaryFile(nil, root, key, "\x6f\x13\x80\x00\x00\x00\x00\x00\x00\x01"),
		"the longest list":      binaryFile(nil, root, key, "\xaf\x13\xff\xff\xff\xff\xff\xff\xff\xff"),
		"the longest keys":      binaryFile(nil, "\xdf\x13\x7f\xff\xff\xff\xff\xff\xff\xff", key),
		"a length of a length":  binaryFile(nil, root, key, "\x5f\x1f"),
		"a list in itself":      binaryFile(nil, root, key, "\xa1\x02"),
		"often in itself":       binaryFile(nil, root, key, many(2)),
		"keys in themselves":    binaryFile(nil, "\xd1\x01\x00", key),
		"a key that is a list":  binaryFile(nil, "\xd1\x00\x00"),
		"a value nobody names":  binaryFile(nil, root, key, "\x08", "\x58my notes"),
		"bytes after a value":   binaryFile(nil, root, key, "\x08my notes"),
		"zeros after a value":   binaryFile(nil, root, key, "\x08\x00\x00"),
		"bytes after offsets":   binaryFile(number(8, 2), "\xd1\x01\x01", key, ""),
		"a byte in the end":     binaryFile(size(0, 1), root, key, "\x08"),
		"very deep":             binaryFile(nil, deep...),
		"very many":             binaryFile(nil, wide...),
		"a long text often":     binaryFile(nil, root, key, many(3), long),
		"a very large file":     binaryFile(nil, root, key, "\x5f\x12\x01\x00\x00\x00"+strings.Repeat("x", 16<<20)),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			type answer struct {
				got map[string]any
				err error
			}
			done := make(chan answer, 1)
			go func() {
				got, err := parsePlist(data)
				done <- answer{got, err}
			}()
			select {
			case a := <-done:
				if !errors.Is(a.err, ErrInvalidPlist) || a.got != nil {
					t.Errorf("parsePlist = %d values, %v; want an error", len(a.got), a.err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("parsePlist still works after 10 seconds")
			}
		})
	}
}

func FuzzABinarySettingsFile(f *testing.F) {
	f.Add(binaryFile(nil, "\xd1\x01\x02", "\x51k", "\xa2\x03\x04", "\x13\x00\x00\x00\x00\x00\x00\x00\x01", "\x62\x00\xe4\x4e\x2d"))
	f.Add(binaryFile(nil, "\xd2\x01\x02\x03\x04", "\x51k", "\x5f\x10\x0faaaaaaaaaaaaaaa", "\x09", "\xa1\x01"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if got, err := parseBinaryPlist(data); (err == nil) != (got != nil) || err != nil && !errors.Is(err, ErrInvalidPlist) {
			t.Errorf("parseBinaryPlist = %v, %v", got, err)
		}
	})
}

func TestOtherBinarySettings(t *testing.T) {
	t.Parallel()
	const long = "a text of more than 15 letters"
	// The values are a list with one key, the key and its value.
	file := func(value string) []byte { return binaryFile(nil, "\xd1\x01\x02", "\x51k", value) }
	for name, tc := range map[string]struct {
		value string
		want  any
	}{
		"true": {"\x09", true}, "a long text": {"\x5f\x10" + string([]byte{byte(len(long))}) + long, long}, "other letters": {"\x62\x00\xe4\x4e\x2d", "\u00e4\u4e2d"},
		"a negative number": {"\x13\xff\xff\xff\xff\xff\xff\xff\xfe", int64(-2)}, "no value inside": {"\xa0", []any(nil)},
		"a date": {"\x33\x00\x00\x00\x00\x00\x00\x00\x00", nil}, "data": {"\x41x", nil}, "itself": {"\xa1\x02", nil}, "a number of 16 bytes": {"\x14" + strings.Repeat("\x00", 16), nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := parsePlist(file(tc.value))
			if tc.want == nil {
				if !errors.Is(err, ErrInvalidPlist) {
					t.Errorf("parsePlist = %v, %v, want an error", got, err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, map[string]any{"k": tc.want}) {
				t.Errorf("parsePlist = %#v, %v, want %#v", got, err, tc.want)
			}
		})
	}
}
