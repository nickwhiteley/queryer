package nl

import "strings"

// section is one heading block parsed from a ".queryer" overlay file (Q12).
// heading is "" for any content appearing before the first heading line.
type section struct {
	heading string
	body    string
}

// parseSections splits raw ".queryer" content into heading blocks. A heading
// is a non-blank line with no leading whitespace, not starting with "-",
// whose last non-whitespace character is ':'. Everything up to the next
// heading (or EOF) is that heading's body.
func parseSections(raw string) []section {
	if strings.TrimSpace(raw) == "" {
		return nil
	}

	var sections []section
	var heading string
	var lines []string
	flush := func() {
		body := strings.TrimSpace(strings.Join(lines, "\n"))
		if heading != "" || body != "" {
			sections = append(sections, section{heading: heading, body: body})
		}
		lines = nil
	}

	for _, line := range strings.Split(raw, "\n") {
		if isHeading(line) {
			flush()
			heading = strings.TrimSpace(line)
			continue
		}
		lines = append(lines, line)
	}
	flush()
	return sections
}

// maxHeadingLen bounds heading lines to short labels ("Business rules:") so
// prose sentences that happen to end in a colon (e.g. "...do not confuse
// them:" mid-paragraph) aren't mistaken for a new section.
const maxHeadingLen = 60

func isHeading(line string) bool {
	trimmed := strings.TrimRight(line, " \t")
	if trimmed == "" || len(trimmed) > maxHeadingLen {
		return false
	}
	if trimmed[0] == ' ' || trimmed[0] == '\t' || trimmed[0] == '-' {
		return false
	}
	if !strings.HasSuffix(trimmed, ":") {
		return false
	}
	// Headings are short labels, not sentences: reject internal '.'/':'/';'.
	return !strings.ContainsAny(trimmed[:len(trimmed)-1], ".:;")
}

// find returns the trimmed body of the first section matching heading
// exactly, or "" if there's no match.
func find(sections []section, heading string) string {
	for _, s := range sections {
		if s.heading == heading {
			return s.body
		}
	}
	return ""
}
