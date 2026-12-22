package render

import "strings"

// dshLineDoc keeps the untouched source lines byte-for-byte, including their
// original line endings and whether the file ends with a newline. Rewrites
// replace only the managed line ranges; all other lines are emitted from raws
// and endings unchanged.
type dshLineDoc struct {
	lines      []string
	raws       []string
	endings    []string
	defaultEOL string
}

func newDSHLineDoc(text string) *dshLineDoc {
	doc := &dshLineDoc{defaultEOL: "\n"}
	if text == "" {
		return doc
	}
	parts := strings.Split(text, "\n")
	endsWithNewline := strings.HasSuffix(text, "\n")
	if endsWithNewline {
		parts = parts[:len(parts)-1]
	}
	for index, raw := range parts {
		ending := ""
		if index < len(parts)-1 || endsWithNewline {
			ending = "\n"
		}
		doc.raws = append(doc.raws, raw)
		doc.lines = append(doc.lines, strings.TrimSuffix(raw, "\r"))
		doc.endings = append(doc.endings, ending)
		if ending == "\n" && strings.HasSuffix(raw, "\r") && doc.defaultEOL == "\n" {
			doc.defaultEOL = "\r\n"
		}
	}
	return doc
}

func (d *dshLineDoc) Lines() []string {
	return d.lines
}

func (d *dshLineDoc) Text() string {
	var builder strings.Builder
	for index := range d.lines {
		builder.WriteString(d.raws[index])
		builder.WriteString(d.endings[index])
	}
	return builder.String()
}

func (d *dshLineDoc) effectiveEnding(index int) string {
	ending := d.endings[index]
	if ending == "\n" && strings.HasSuffix(d.raws[index], "\r") {
		return "\r\n"
	}
	return ending
}

func (d *dshLineDoc) Insert(at int, block []string) {
	if len(block) == 0 {
		return
	}
	if at < 0 {
		at = 0
	}
	if at > len(d.lines) {
		at = len(d.lines)
	}
	eol := d.defaultEOL
	preserveNoFinalNewline := at == len(d.lines) && len(d.lines) > 0 && d.endings[len(d.endings)-1] == ""
	if preserveNoFinalNewline {
		last := len(d.lines) - 1
		if strings.HasSuffix(d.raws[last], "\r") {
			d.endings[last] = "\n"
		} else {
			d.endings[last] = eol
		}
	}
	newLines := make([]string, len(block))
	newRaws := make([]string, len(block))
	newEndings := make([]string, len(block))
	for index, line := range block {
		newLines[index] = line
		newRaws[index] = line
		newEndings[index] = eol
	}
	if preserveNoFinalNewline {
		newEndings[len(block)-1] = ""
	}
	d.lines = insertStringsAt(d.lines, at, newLines)
	d.raws = insertStringsAt(d.raws, at, newRaws)
	d.endings = insertStringsAt(d.endings, at, newEndings)
}

func (d *dshLineDoc) Replace(start, end int, block []string) {
	if start < 0 {
		start = 0
	}
	if end > len(d.lines) {
		end = len(d.lines)
	}
	if start > end {
		start = end
	}
	if start == end {
		d.Insert(start, block)
		return
	}
	eol := d.defaultEOL
	preserveNoFinalNewline := end == len(d.lines) && d.endings[end-1] == ""
	lastEnding := d.effectiveEnding(end - 1)
	if lastEnding == "" && end < len(d.lines) {
		lastEnding = eol
	}
	newLines := make([]string, len(block))
	newRaws := make([]string, len(block))
	newEndings := make([]string, len(block))
	for index, line := range block {
		newLines[index] = line
		newRaws[index] = line
		newEndings[index] = eol
		if index == len(block)-1 {
			if preserveNoFinalNewline {
				newEndings[index] = ""
			} else if lastEnding != "" {
				newEndings[index] = lastEnding
			}
		}
	}
	d.lines = replaceStringsRange(d.lines, start, end, newLines)
	d.raws = replaceStringsRange(d.raws, start, end, newRaws)
	d.endings = replaceStringsRange(d.endings, start, end, newEndings)
}

func (d *dshLineDoc) AppendSeparatedBlock(block []string) {
	if len(block) == 0 {
		return
	}
	if len(d.lines) > 0 && strings.TrimSpace(d.lines[len(d.lines)-1]) != "" {
		d.Insert(len(d.lines), []string{""})
	}
	d.Insert(len(d.lines), block)
}

func (d *dshLineDoc) DropMatchingLines(match func(string) bool) {
	for index := len(d.lines) - 1; index >= 0; index-- {
		if match(d.lines[index]) {
			d.Replace(index, index+1, nil)
		}
	}
}

func insertStringsAt(values []string, at int, block []string) []string {
	out := make([]string, 0, len(values)+len(block))
	out = append(out, values[:at]...)
	out = append(out, block...)
	out = append(out, values[at:]...)
	return out
}

func replaceStringsRange(values []string, start, end int, block []string) []string {
	out := make([]string, 0, len(values)-(end-start)+len(block))
	out = append(out, values[:start]...)
	out = append(out, block...)
	out = append(out, values[end:]...)
	return out
}
