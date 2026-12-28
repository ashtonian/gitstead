package config

import "context"

// File is a config file and how it is loaded, so that whoever changes the
// file can load it again as it was loaded before.
type File struct {
	path string
	opts []Option
}

// NewFile returns the config file at path, which opts load.
func NewFile(path string, opts ...Option) File {
	file := File{path: path, opts: opts}
	return file
}

// Path is where the file is, or would be.
func (f File) Path() string { return f.path }

// Load reads the config as the file has it now (see Load).
func (f File) Load(ctx context.Context) (*Config, error) {
	cfg, err := Load(ctx, f.path, f.opts...)
	return cfg, err
}
