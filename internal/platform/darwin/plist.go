package darwin

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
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

func plistName(tag string) xml.Name {
	return xml.Name{Local: tag}
}

// parsePlistXML decodes an Apple XML property list (<plist><dict>...</dict></plist>)
// into Go maps, slices, strings, ints, floats and booleans without external
// dependencies.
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
		n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: integer %q: %w", ErrInvalidPlist, text, err)
		}
		return n, nil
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
