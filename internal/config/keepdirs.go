package config

// KeepDirs are the folders gitstead is configured to work in: where repos,
// workspaces and their caches, archives, backups, mirrors and its own state,
// at stateDir, go. Each holds everything of its kind, so none is ever deleted.
func (c *Config) KeepDirs(stateDir string) []string {
	dirs := []string{
		ExpandHome(c.BaseDir), c.WorkspaceDefaults.Root, c.WorkspaceDefaults.CacheRoot,
		c.Backup.ArchiveDir, c.Backup.PatchDir, c.Mirror.Dir, stateDir,
	}
	for _, o := range c.Overrides {
		if o.BaseDir != "" {
			base := ExpandHome(o.BaseDir)
			dirs = append(dirs, base)
		}
	}
	for _, w := range c.Workspaces {
		if w.Root != "" {
			dirs = append(dirs, w.Root)
		}
	}
	return dirs
}
