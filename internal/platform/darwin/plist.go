package darwin

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ErrInvalidPlist reports malformed Apple XML plist output.
var ErrInvalidPlist = errors.New("invalid XML plist")

const (
	plistTagPlist   = "plist"
	plistTagDict    = "dict"
	plistTagArray   = "array"
	plistTagKey     = "key"
	plistTagString  = "string"
	plistTagDate    = "date"
	plistTagData    = "data"
	plistTagInteger = "integer"
	plistTagReal    = "real"
	plistTagTrue    = "true"
	plistTagFalse   = "false"
)

// ErrPlistText reports a text that wskit does not write into a file for launchd.
var ErrPlistText = errors.New("a file for launchd cannot hold a text with invalid characters, or with a control character other than a line break or a tab")

// PlistLine is PlistText for a path or a label, which never has several lines.
func PlistLine(s string) (string, error) {
	if strings.ContainsAny(s, "\n\t") {
		return "", fmt.Errorf("%w: %q must be one line without a tab", ErrPlistText, s)
	}
	return PlistText(s)
}

// PlistText returns s for an argument or a variable in a file for launchd. Every such
// file of the kit uses it or PlistLine.
//
// Do not use xml.EscapeText here. It writes a line break as &#xA;, and launchd of macOS
// 26.5.2 then kept only the first line of the argument, and the job still ended with 0.
// plutil read all lines of the same file, so neither plutil nor the status of the job
// shows this fault. A line break that was written as it is, or as &#10;, arrived whole
// (seen in a virtual Mac on 25 December 2026). So this function writes line breaks and tabs
// as they are, and escapes only &, < and >, which have names. It refuses all other control
// characters: XML forbids most of them, and turns a carriage return into a line break.
func PlistText(s string) (string, error) {
	if !utf8.ValidString(s) || strings.ContainsFunc(s, notInPlist) {
		return "", ErrPlistText
	}
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s), nil
}

func notInPlist(r rune) bool {
	return unicode.IsControl(r) && r != '\n' && r != '\t' || r == '\uFFFE' || r == '\uFFFF'
}

func plistName(tag string) xml.Name {
	return xml.Name{Local: tag}
}

// parsePlistXML decodes an Apple XML property list (<plist><dict>...</dict></plist>)
// into Go maps, slices, strings, integers (see plistInteger), floats and booleans
// without external dependencies.
func parsePlistXML(data []byte) (map[string]any, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: empty plist", ErrInvalidPlist)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidPlist, err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if se.Name != plistName(plistTagPlist) {
			return nil, fmt.Errorf("%w: root element %v, want plist", ErrInvalidPlist, se.Name)
		}
		val, err := decodeNextPlistValue(dec)
		if err != nil {
			return nil, err
		}
		dict, ok := val.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: top-level plist value is %T, want dict", ErrInvalidPlist, val)
		}
		// Without the end of the document it can be cut off.
		if err := dec.Skip(); err != nil {
			return nil, fmt.Errorf("%w: the end is missing: %w", ErrInvalidPlist, err)
		}
		return dict, nil
	}
}

func decodeNextPlistValue(dec *xml.Decoder) (any, error) {
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidPlist, err)
		}
		if se, ok := tok.(xml.StartElement); ok {
			return decodePlistElement(dec, se)
		}
	}
}

func decodePlistElement(dec *xml.Decoder, start xml.StartElement) (any, error) {
	switch start.Name {
	case plistName(plistTagDict):
		return decodePlistDict(dec)
	case plistName(plistTagArray):
		return decodePlistArray(dec)
	case plistName(plistTagString), plistName(plistTagDate), plistName(plistTagData):
		return decodePlistText(dec, start.Name)
	case plistName(plistTagInteger):
		text, err := decodePlistText(dec, start.Name)
		if err != nil {
			return nil, err
		}
		return plistInteger(text)
	case plistName(plistTagReal):
		text, err := decodePlistText(dec, start.Name)
		if err != nil {
			return nil, err
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if err != nil {
			return nil, fmt.Errorf("%w: real %q: %w", ErrInvalidPlist, text, err)
		}
		return f, nil
	case plistName(plistTagTrue):
		if err := dec.Skip(); err != nil {
			return nil, fmt.Errorf("%w: skip true: %w", ErrInvalidPlist, err)
		}
		return true, nil
	case plistName(plistTagFalse):
		if err := dec.Skip(); err != nil {
			return nil, fmt.Errorf("%w: skip false: %w", ErrInvalidPlist, err)
		}
		return false, nil
	default:
		return nil, fmt.Errorf("%w: unsupported element %v", ErrInvalidPlist, start.Name)
	}
}

// plistInteger returns an int64, or a *big.Int for a number that does not fit in one:
// macOS writes integers of up to 128 bits. Like macOS, it also reads the form 0x1F.
func plistInteger(text string) (any, error) {
	digits, base := strings.TrimSpace(text), 10
	for _, mark := range []string{"0x", "0X"} {
		if rest, ok := strings.CutPrefix(digits, mark); ok && !strings.HasPrefix(rest, "-") && !strings.HasPrefix(rest, "+") {
			digits, base = rest, 16
			break
		}
	}
	n, ok := new(big.Int).SetString(digits, base)
	if !ok {
		return nil, fmt.Errorf("%w: integer %q", ErrInvalidPlist, text)
	}
	if n.IsInt64() {
		return n.Int64(), nil
	}
	return n, nil
}

func decodePlistDict(dec *xml.Decoder) (map[string]any, error) {
	out := make(map[string]any)
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("%w: dict: %w", ErrInvalidPlist, err)
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name == plistName(plistTagDict) {
				return out, nil
			}
		case xml.StartElement:
			if t.Name != plistName(plistTagKey) {
				return nil, fmt.Errorf("%w: expected <key> inside <dict>, got <%v>", ErrInvalidPlist, t.Name)
			}
			key, err := decodePlistText(dec, t.Name)
			if err != nil {
				return nil, err
			}
			val, err := decodeNextPlistValue(dec)
			if err != nil {
				return nil, err
			}
			out[key] = val
		}
	}
}

func decodePlistArray(dec *xml.Decoder) ([]any, error) {
	var out []any
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("%w: array: %w", ErrInvalidPlist, err)
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if t.Name == plistName(plistTagArray) {
				return out, nil
			}
		case xml.StartElement:
			val, err := decodePlistElement(dec, t)
			if err != nil {
				return nil, err
			}
			out = append(out, val)
		}
	}
}

func decodePlistText(dec *xml.Decoder, endName xml.Name) (string, error) {
	var b strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", fmt.Errorf("%w: <%v>: %w", ErrInvalidPlist, endName, err)
		}
		switch t := tok.(type) {
		case xml.CharData:
			b.Write(t)
		case xml.EndElement:
			if t.Name == endName {
				return b.String(), nil
			}
		}
	}
}
