package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// ErrWorkspaceExists is returned by SaveWorkspace when the named workspace is
// already declared in the config file and overwrite was not requested.
var ErrWorkspaceExists = errors.New("workspace already declared in config")

// SaveWorkspace appends w to the `workspaces:` sequence in the config file at
// path, preserving existing content and comments via a yaml.Node round-trip. If
// a workspace with the same name already exists it returns ErrWorkspaceExists
// unless overwrite is true, in which case the existing entry is replaced.
//
// When the config file does not exist it is created holding just the
// workspace. The written file is re-loaded and validated before returning, so
// a successful call never leaves an invalid config.
func SaveWorkspace(ctx context.Context, path string, w Workspace, overwrite bool) error {
	doc, err := OpenDocument(path)
	if err != nil {
		return err
	}
	named := Named(w.Name)
	if doc.Has("workspaces", named) && !overwrite {
		err = fmt.Errorf("%w: %q (use --force to overwrite)", ErrWorkspaceExists, w.Name)
		return err
	}
	err = doc.Upsert("workspaces", named, w)
	if err != nil {
		return err
	}
	err = doc.Save(ctx)
	if err != nil {
		err = fmt.Errorf("saving workspace: %w", err)
		return err
	}
	return nil
}

// loadOrInitDocument reads path into a YAML document node, with the
// indentation its blocks use (indentOf), or starts an empty one when the
// file is absent: defaults apply on load, so a new config holds only what
// was chosen.
func loadOrInitDocument(path string) (*yaml.Node, int, error) {
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		var root yaml.Node
		err = yaml.Unmarshal(data, &root)
		if err != nil {
			err = fmt.Errorf("parsing config %s: %w", path, err)
			return nil, 0, err
		}
		indent := indentOf(data)
		if root.Kind == 0 { // empty file -> start a fresh mapping
			fresh := newEmptyDocument()
			return fresh, indent, nil
		}
		parsed := &root
		return parsed, indent, nil
	case os.IsNotExist(err):
		fresh := newEmptyDocument()
		return fresh, defaultIndent, nil
	default:
		err = fmt.Errorf("reading config %s: %w", path, err)
		return nil, 0, err
	}
}

// defaultIndent is how far a file gitstead starts indents its blocks.
const defaultIndent = 4

// indentOf is how far data indents its blocks: the fewest leading spaces
// of any indented line, so writing a file back keeps its look; with none
// indented, defaultIndent. Comments don't count: the encoder places them
// with what they annotate.
func indentOf(data []byte) int {
	indent := 0
	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " ")
		spaces := len(line) - len(trimmed)
		blank := strings.TrimSpace(trimmed) == ""
		comment := strings.HasPrefix(trimmed, "#")
		if spaces == 0 || blank || comment {
			continue
		}
		if indent == 0 || spaces < indent {
			indent = spaces
		}
	}
	if indent == 0 {
		return defaultIndent
	}
	return indent
}

func newEmptyDocument() *yaml.Node {
	emptyDocument := &yaml.Node{
		Kind:    yaml.DocumentNode,
		Content: []*yaml.Node{{Kind: yaml.MappingNode}},
	}
	return emptyDocument
}

// findOrCreateSeq returns the sequence node for the given top-level mapping key,
// creating an empty one (key + sequence) if it is absent.
func findOrCreateSeq(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			v := mapping.Content[i+1]
			if v.Kind != yaml.SequenceNode {
				v.Kind = yaml.SequenceNode
				v.Tag = "!!seq"
				v.Content = nil
			}
			return v
		}
	}
	keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	seqNode := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	mapping.Content = append(mapping.Content, keyNode, seqNode)
	return seqNode
}
