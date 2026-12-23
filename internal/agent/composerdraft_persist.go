package agent

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const composerDraftFile = "composer-draft.json"
const composerDraftMaxBytes = composerDraftMaxChars*8 + 1024

// 草稿另存本機，既有的同步閘門照舊；臨時對話的草稿不會因此上傳。
type savedComposerDraft struct {
	Text string  `json:"text"`
	Rev  int64   `json:"rev"`
	At   int64   `json:"at"`
	From *string `json:"from,omitempty"`
}

func init() {
	registerDeleteHook(func(h *Hub, c *Conv) bool {
		delete(h.draftsOf(), c.Meta.ID)
		c.composerDraft = nil
		return false
	})
}

// c 上留同一份草稿，shutdown 清理同步快取後，對話仍能存下最後的字。
func (h *Hub) rememberComposerDraft(c *Conv, d *composerDraftView) {
	if c == nil || c.Meta.IsDraft {
		return
	}
	c.composerDraft = d
	c.composerDraftDirty = true
}

func (c *Conv) saveComposerDraft(h *Hub) {
	path := filepath.Join(h.convDir(c.Meta.ID), composerDraftFile)
	d := c.composerDraft
	if d == nil || strings.TrimSpace(d.text) == "" {
		if err := os.Remove(path); err == nil || os.IsNotExist(err) {
			c.composerDraftDirty = false
		}
		return
	}
	data, err := json.Marshal(savedComposerDraft{Text: d.text, Rev: d.rev, At: d.at, From: d.from})
	if err != nil {
		return
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".composer-draft-*")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err != nil {
		f.Close()
		return
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return
	}
	if err = f.Close(); err != nil {
		return
	}
	if os.Rename(f.Name(), path) == nil {
		c.composerDraftDirty = false
	}
}

func (c *Conv) loadComposerDraft(h *Hub) {
	f, err := os.Open(filepath.Join(h.convDir(c.Meta.ID), composerDraftFile))
	if err != nil {
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, composerDraftMaxBytes+1))
	if err != nil || len(data) > composerDraftMaxBytes {
		return
	}
	var saved savedComposerDraft
	if json.Unmarshal(data, &saved) != nil || strings.TrimSpace(saved.Text) == "" || utf8.RuneCountInString(saved.Text) > composerDraftMaxChars || saved.Rev < 0 || saved.At < 0 {
		return
	}
	d := &composerDraftView{convID: c.Meta.ID, text: saved.Text, rev: saved.Rev, at: saved.At, from: saved.From}
	c.composerDraft = d
	h.draftsOf()[c.Meta.ID] = d
}
