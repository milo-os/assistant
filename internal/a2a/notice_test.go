package a2a

import (
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

func TestNoticeTextClosesAnOpenCodeBlock(t *testing.T) {
	for answer, want := range map[string]string{
		"half a sentence":                 "\n\nnote",
		"```yaml\nkind: Pod":              "\n```\n\nnote",
		"```yaml\nkind: Pod\n```\nand so": "\n\nnote",
		"~~~\n```\ntext":                  "\n~~~\n\nnote",
		"  ````md\n```\ntext\n```":        "\n````\n\nnote",
		"``` inline ``` text":             "\n\nnote",
		"Type this:\n\n    ```\n    text": "\n\nnote",
		"Type this:\n\n\t```\n\ttext":     "\n\nnote",
		"```md\n    ```\ntext":            "\n```\n\nnote",
		"   ```\ntext":                    "\n```\n\nnote",
	} {
		if got := NoticeText(answer, "note"); got != want {
			t.Errorf("NoticeText(%q) = %q, want %q", answer, got, want)
		}
	}
}

func TestExecute_NoticeFollowsTheAnswerAsItsOwnPart(t *testing.T) {
	for name, deltas := range map[string][]string{"streamed": {"half an ", "answer"}, "not streamed": nil} {
		t.Run(name, func(t *testing.T) {
			exec := NewExecutor(scriptRunner{deltas: deltas,
				result: RunResult{State: RunCompleted, Text: "half an answer", Notice: "note"}}, nil)
			events, errs := collect(exec, execCtx("hi", "proj"))
			if len(errs) != 0 {
				t.Fatal(errs)
			}
			text := ""
			var last *a2a.TaskArtifactUpdateEvent
			for _, e := range events {
				if a, ok := e.(*a2a.TaskArtifactUpdateEvent); ok {
					last = a
					text += a.Artifact.Parts[0].Text()
				}
			}
			if text != "half an answer\n\nnote" || !last.Append || last.Artifact.Parts[0].Metadata["notice"] != "note" {
				t.Fatalf("artifact = %q, last = %+v", text, last)
			}
			final := lastStatus(t, events).Status
			if final.State != a2a.TaskStateCompleted || len(final.Message.Parts) != 2 ||
				final.Message.Parts[0].Text() != "half an answer" || final.Message.Parts[1].Metadata["notice"] != "note" {
				t.Fatalf("final status = %+v", final)
			}
		})
	}
}
