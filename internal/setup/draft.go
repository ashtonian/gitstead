package setup

import (
	"context"
	"fmt"
	"os"

	"github.com/ashtonian/gitstead/internal/config"
	"github.com/ashtonian/gitstead/internal/gitops"
)

// Existing loads the config at path, with its fragments, or nil if there is
// none yet. It is the top level, without this machine's machines: section:
// setup writes its answers to the top level.
func Existing(ctx context.Context, path string) (*config.Config, error) {
	files, err := config.FilesFor(path)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, nil
	}
	cfg, err := config.Load(ctx, path, config.WithOptionalFile())
	if err != nil {
		err = fmt.Errorf("%s is invalid; fix it or move it aside before running setup: %w", path, err)
		return nil, err
	}
	topLevel := cfg.TopLevel()
	return topLevel, nil
}

// Draft is a config file as answers make it, not yet written.
type Draft struct {
	// Config is what the file will load as.
	Config *config.Config
	// Text is the file; Diff how it differs from the one there now, "" when
	// it doesn't.
	Text []byte
	Diff string

	file config.File
	doc  *config.Document
}

// NewDraft puts answers into file, changing nothing on disk.
func NewDraft(ctx context.Context, file config.File, answers Answers) (*Draft, error) {
	path := file.Path()
	doc, err := config.OpenDocument(path)
	if err != nil {
		return nil, err
	}
	before, _ := os.ReadFile(path) // none yet reads as empty
	err = Render(doc, answers)
	if err != nil {
		return nil, err
	}
	text, err := doc.Bytes()
	if err != nil {
		return nil, err
	}
	cfg, err := doc.Check(ctx)
	if err != nil {
		err = fmt.Errorf("the answers make an invalid config: %w", err)
		return nil, err
	}
	// The diff is only for reading; the draft stands without one.
	diff, _ := gitops.DiffText(ctx, before, text)
	draft := &Draft{Config: cfg, Text: text, Diff: diff, file: file, doc: doc}
	return draft, nil
}

// Write writes the file, and returns the config it now loads as.
func (d *Draft) Write(ctx context.Context) (*config.Config, error) {
	err := d.doc.Save(ctx)
	if err != nil {
		return nil, err
	}
	cfg, err := d.file.Load(ctx)
	return cfg, err
}
