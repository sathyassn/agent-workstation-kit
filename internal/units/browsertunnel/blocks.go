package browsertunnel

import (
	"bytes"
	"fmt"
	"strings"
)

type managedBlock struct {
	name string
	body string
	top  bool
}

const hookProgram = "wskit-browser-hook"

func includeBlock() managedBlock {
	return managedBlock{
		name: "browser-tunnel include",
		body: "Include ~/.ssh/config.d/agent-workstations\n",
		top:  true,
	}
}

func hookBlock() managedBlock {
	return managedBlock{
		name: "browser-tunnel hook",
		body: "if [[ -n ${SSH_CONNECTION:-} ]]; then\n    export BROWSER=" + hookProgram + "\nfi\n",
	}
}

func (b managedBlock) begin() string { return "# BEGIN wskit " + b.name }
func (b managedBlock) end() string   { return "# END wskit " + b.name }

const (
	joinedLine  = " (added newline)"
	createdFile = " (created file)"
)

type region struct {
	start   int
	end     int
	created bool
}

func (r region) present() bool { return r.end > r.start }

func (r region) content(data []byte) []byte { return data[r.start:r.end] }

func (r region) replace(data, body []byte) []byte {
	out := make([]byte, 0, len(data)-r.end+r.start+len(body))
	out = append(out, data[:r.start]...)
	out = append(out, body...)
	return append(out, data[r.end:]...)
}

func (r region) remove(data []byte) []byte {
	// A newly appended foreign line still needs a separator from an
	// unterminated line that originally preceded the block.
	if r.present() && r.end < len(data) && data[r.start] == '\n' {
		r.start++
	}
	out := r.replace(data, nil)
	if r.created && len(out) == 0 {
		return nil
	}
	return out
}

func (b managedBlock) find(data []byte) (region, error) {
	var r region
	start := -1
	created := false
	for offset := 0; offset < len(data); {
		line, _, found := bytes.Cut(data[offset:], []byte("\n"))
		next := offset + len(line)
		if found {
			next++
		}
		text := strings.TrimSuffix(string(line), "\r")
		switch text {
		case b.begin(), b.begin() + joinedLine, b.begin() + createdFile:
			if start >= 0 || r.present() {
				return region{}, fmt.Errorf("%w: duplicate %s marker", ErrConfig, b.name)
			}
			start = offset
			created = text == b.begin()+createdFile
			if text == b.begin()+joinedLine {
				if b.top || offset == 0 {
					return region{}, fmt.Errorf("%w: invalid %s marker", ErrConfig, b.name)
				}
				// Keep track of the newline inserted after an unterminated
				// foreign line so removal restores the original bytes.
				start--
			}
		case b.end():
			if start < 0 {
				return region{}, fmt.Errorf("%w: unmatched %s end marker", ErrConfig, b.name)
			}
			r = region{start: start, end: next, created: created}
			start = -1
		}
		offset = next
	}
	if start >= 0 {
		return region{}, fmt.Errorf("%w: unmatched %s begin marker", ErrConfig, b.name)
	}
	return r, nil
}

func (b managedBlock) edit(data []byte, enable bool) ([]byte, error) {
	r, err := b.find(data)
	if err != nil {
		return nil, err
	}
	if !enable {
		if r.present() {
			return r.remove(data), nil
		}
		return data, nil
	}
	// Mark files created by the kit so removal can distinguish them from
	// existing files, including empty files and files with older markers.
	created := data == nil || r.created
	if b.top && r.present() && r.start != 0 {
		data = r.replace(data, nil)
		r = region{}
	}
	if !b.top && !r.present() {
		r = region{start: len(data), end: len(data)}
	}
	marker := b.begin()
	if created {
		marker += createdFile
	} else if !b.top && r.start > 0 && data[r.start-1] != '\n' {
		marker = "\n" + marker + joinedLine
	}
	body := marker + "\n" + b.body + b.end() + "\n"
	return r.replace(data, []byte(body)), nil
}
