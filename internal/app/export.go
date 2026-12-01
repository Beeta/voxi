package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Beeta/voxi/internal/store"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// exportAction is the transcript tab's export button, in the player bar next
// to the transcribe one. There is nothing to export before a transcript
// exists; while a save is under way or a transcription runs it is disabled.
func (a *app) exportAction(c *ui.Context, rec store.Recording) {
	if rec.Transcript == nil {
		return
	}
	a.mu.Lock()
	busy := a.exporting || a.transcribing[rec.ID]
	a.mu.Unlock()
	if toolButton(c, "export", "导出", busy).Clicked() && !busy {
		a.exportTranscript(rec)
	}
}

// exportTranscript asks where to save and writes the transcript as Markdown.
// The save dialog runs off the UI thread: mygo's dialogs post to the main
// thread and wait for it, which would deadlock if the call came from the
// main thread itself.
func (a *app) exportTranscript(rec store.Recording) {
	a.mu.Lock()
	if a.exporting {
		a.mu.Unlock()
		return
	}
	a.exporting = true
	dir, save := a.exportDir, a.saveFile
	a.mu.Unlock()
	a.ping()

	go func() {
		defer func() {
			a.mu.Lock()
			a.exporting = false
			a.mu.Unlock()
			a.ping()
		}()
		if save == nil {
			save = mygo.Dialog.Save
		}
		path, err := save(mygo.SaveDialogOptions{
			Title:       "导出转写",
			DefaultPath: filepath.Join(exportStartDir(dir), exportFileName(rec)),
			ButtonLabel: "导出",
			Filters:     []mygo.FileFilter{{Name: "Markdown", Extensions: []string{"md"}}},
		})
		if err != nil {
			a.setStatus("导出失败：" + err.Error())
			return
		}
		if path == "" {
			return // dismissed
		}
		if filepath.Ext(path) == "" {
			path += ".md"
		}
		if err := os.WriteFile(path, []byte(transcriptMarkdown(rec)), 0o644); err != nil {
			a.setStatus("导出失败：" + err.Error())
			return
		}
		a.mu.Lock()
		a.exportDir = filepath.Dir(path)
		a.mu.Unlock()
		a.setStatus("已导出 " + filepath.Base(path))
	}()
}

// exportStartDir is where the save dialog opens: the folder of the last
// export, else the Desktop, else home.
func exportStartDir(last string) string {
	if fi, err := os.Stat(last); last != "" && err == nil && fi.IsDir() {
		return last
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	if desktop := filepath.Join(home, "Desktop"); dirExists(desktop) {
		return desktop
	}
	return home
}

func dirExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

// transcriptMarkdown renders a recording's transcript as a Markdown document:
// the title, when and how long, then one paragraph per segment with its time
// and speaker. It reads the stored transcript, so the user's edited text and
// renamed speakers are what leave the app.
func transcriptMarkdown(rec store.Recording) string {
	title := strings.TrimSpace(strings.NewReplacer("\n", " ", "\r", " ").Replace(rec.Name))
	if title == "" {
		title = "未命名录音"
	}
	var b strings.Builder
	b.WriteString("# " + title + "\n\n")
	b.WriteString(rec.Created.Format("2006-01-02 15:04") + " · " + formatSecs(rec.Duration) + "\n")
	if rec.Transcript == nil || len(rec.Transcript.Segments) == 0 {
		return b.String()
	}
	b.WriteString("\n## 转写\n\n")
	for _, s := range rec.Transcript.Segments {
		ts := stamp(s.Start, rec.Duration)
		text := strings.TrimSpace(s.Text)
		speaker := strings.TrimSpace(s.Speaker)
		switch {
		case speaker != "" && text != "":
			b.WriteString("**[" + ts + " " + speaker + "]**：" + text + "\n\n")
		case speaker != "":
			b.WriteString("**[" + ts + " " + speaker + "]**\n\n")
		case text != "":
			b.WriteString("**[" + ts + "]** " + text + "\n\n")
		default:
			b.WriteString("**[" + ts + "]**\n\n")
		}
	}
	return b.String()
}

// stamp is a segment's time in the exported file: mm:ss, or h:mm:ss when the
// recording runs past an hour.
func stamp(sec, total float64) string {
	s := int(sec)
	if s < 0 {
		s = 0
	}
	if total >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%02d:%02d", s/60, s%60)
}

// exportFileName names the file after the recording and the day it was made,
// with the characters a file name cannot carry turned into dashes.
func exportFileName(rec store.Recording) string {
	name := strings.Map(func(r rune) rune {
		switch r {
		case '/', ':', '\\', '\n', '\r', '\t':
			return '-'
		}
		if r < 0x20 {
			return -1
		}
		return r
	}, rec.Name)
	name = strings.Trim(name, " .-")
	if name == "" {
		name = "转写"
	}
	if runes := []rune(name); len(runes) > 60 {
		name = string(runes[:60])
	}
	return name + "-" + rec.Created.Format("2006-01-02") + ".md"
}
