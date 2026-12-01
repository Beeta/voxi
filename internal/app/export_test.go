package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Beeta/voxi/internal/asr"
	"github.com/Beeta/voxi/internal/store"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// TestTranscriptMarkdown pins the exported document: the title, when and how
// long, then one paragraph per segment with its time and speaker, and no
// paragraph at all for a segment that lost both its text and its speaker.
func TestTranscriptMarkdown(t *testing.T) {
	rec := store.Recording{
		Name:     "周会 · 数据资产",
		Created:  time.Date(2026, 12, 1, 19, 52, 0, 0, time.Local),
		Duration: 3725,
		Transcript: &store.Transcript{Segments: []store.Segment{
			{Start: 6, End: 15, Text: "今天主要过三件事。", Speaker: "主持人"},
			{Start: 3661, End: 3670, Text: "  ", Speaker: ""},
			{Start: 61.6, End: 70, Text: "没有说话人的一段。"},
		}},
	}
	want := "# 周会 · 数据资产\n" +
		"\n" +
		"2026-12-01 19:52 · 62:05\n" +
		"\n" +
		"## 转写\n" +
		"\n" +
		"**[0:00:06 主持人]**：今天主要过三件事。\n" +
		"\n" +
		"**[1:01:01]**\n" +
		"\n" +
		"**[0:01:01]** 没有说话人的一段。\n" +
		"\n"
	if got := transcriptMarkdown(rec); got != want {
		t.Errorf("transcriptMarkdown:\n%q\nwant:\n%q", got, want)
	}
}

// TestTranscriptMarkdownKeepsEdits: what the user typed in and renamed is
// what leaves the app, not what the service returned.
func TestTranscriptMarkdownKeepsEdits(t *testing.T) {
	rec := store.Recording{
		Name:     "访谈",
		Created:  time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local),
		Duration: 90,
		Transcript: &store.Transcript{Segments: []store.Segment{
			{Start: 0, End: 3, Text: "改过的文字", Speaker: "老王"},
		}},
	}
	got := transcriptMarkdown(rec)
	for _, want := range []string{"改过的文字", "老王", "**[00:00 老王]**"} {
		if !strings.Contains(got, want) {
			t.Errorf("export drops %q:\n%s", want, got)
		}
	}
}

// TestExportFileName: the name carries the recording and its date, with the
// characters a file name cannot hold turned into dashes.
func TestExportFileName(t *testing.T) {
	day := time.Date(2026, 12, 1, 19, 52, 0, 0, time.Local)
	cases := []struct{ name, want string }{
		{"周会 · 数据资产", "周会 · 数据资产-2026-12-01.md"},
		{"会议/纪要: 复述", "会议-纪要- 复述-2026-12-01.md"},
		{"", "转写-2026-12-01.md"},
		{"   ", "转写-2026-12-01.md"},
		{strings.Repeat("长", 80), strings.Repeat("长", 60) + "-2026-12-01.md"},
	}
	for _, c := range cases {
		rec := store.Recording{Name: c.name, Created: day}
		if got := exportFileName(rec); got != c.want {
			t.Errorf("exportFileName(%q) = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestExportWritesTheTranscript: the button on the transcript tab asks for a
// place to save and writes the Markdown there; a recording without a
// transcript has no button.
func TestExportWritesTheTranscript(t *testing.T) {
	a, rec := asrApp(t, func(func(asr.Progress)) (*store.Transcript, error) { return nil, nil })
	a.lib.SetTranscript(rec.ID, &store.Transcript{Segments: []store.Segment{
		{Start: 0, End: 3, Text: "今天开个短会。", Speaker: "主持人"},
	}})
	a.selected = rec.ID
	out := filepath.Join(t.TempDir(), "out.md")
	asked := make(chan mygo.SaveDialogOptions, 1)
	a.saveFile = func(o mygo.SaveDialogOptions) (string, error) {
		asked <- o
		return out, nil
	}

	tt := ui.NewTester(a.view, 968, 704)
	tt.Frame()
	if err := tt.Click("导出"); err != nil {
		t.Fatalf("no export button on the transcript tab: %v", err)
	}
	opts := <-asked
	if ext := filepath.Ext(opts.DefaultPath); ext != ".md" {
		t.Errorf("save dialog defaults to %q, want a .md file", opts.DefaultPath)
	}
	for i := 0; i < 200; i++ {
		if _, err := os.Stat(out); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the export was not written: %v", err)
	}
	for _, want := range []string{"# 会议", "## 转写", "**[00:00 主持人]**：今天开个短会。"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the export drops %q:\n%s", want, data)
		}
	}

	// A recording that was never transcribed has nothing to export.
	rawRec := a.lib.Add("没识别", filepath.Join(t.TempDir(), "b.m4a"), 10)
	a.selected = rawRec.ID
	tt.Frame()
	if tt.HasText("导出") {
		t.Errorf("the export button is offered without a transcript")
	}
}
