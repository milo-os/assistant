package a2a

import (
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

// noticeKey is the metadata key that marks a text part as a notice and holds
// its plain text. internal/patchcli reads the same key.
const noticeKey = "notice"

// NoticeText is notice as text to put after answer, for a client that has no
// other place to show it. It first closes a code block the answer left open.
func NoticeText(answer, notice string) string {
	if fence := openFence(answer); fence != "" {
		return "\n" + fence + "\n\n" + notice
	}
	return "\n\n" + notice
}

func noticePart(answer, notice string) *a2a.Part {
	part := a2a.NewTextPart(NoticeText(answer, notice))
	part.Metadata = map[string]any{noticeKey: notice}
	return part
}

func openFence(text string) string {
	open := ""
	for line := range strings.SplitSeq(text, "\n") {
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		if len(indent) >= 4 || strings.Contains(indent, "\t") {
			continue
		}
		line = strings.TrimSpace(line)
		if line == "" || (line[0] != '`' && line[0] != '~') {
			continue
		}
		rest := strings.TrimLeft(line, line[:1])
		run := line[:len(line)-len(rest)]
		switch {
		case open == "" && len(run) >= 3 && (run[0] == '~' || !strings.Contains(rest, "`")):
			open = run
		case open != "" && rest == "" && run[0] == open[0] && len(run) >= len(open):
			open = ""
		}
	}
	return open
}
