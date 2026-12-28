//go:build !darwin

package pathutil

import "os"

// cloneFile leaves the copy to io.Copy, which on Linux uses copy_file_range:
// that shares blocks where the filesystem can.
func cloneFile(*os.Root, *os.File, string) (bool, error) {
	return false, nil
}
