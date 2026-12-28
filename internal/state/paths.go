package state

// Paths returns every folder s records: tracked repos' clones, workspaces'
// folders, and their replicas and copies. One recorded without a folder is
// passed over.
func (s *State) Paths() []string {
	var paths []string
	for _, repo := range s.Repos {
		paths = appendPath(paths, repo.LocalPath)
	}
	for _, ws := range s.Workspaces {
		paths = appendPath(paths, ws.Dir)
		for _, replica := range ws.Replicas {
			paths = appendPath(paths, replica.Path)
			for _, c := range replica.Copies {
				paths = appendPath(paths, c.Path)
			}
		}
	}
	return paths
}

func appendPath(paths []string, path string) []string {
	if path == "" {
		return paths
	}
	paths = append(paths, path)
	return paths
}
