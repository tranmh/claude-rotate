//go:build !linux

package main

// statFS identifies the file system that holds dir. Here every directory
// counts as being on the same one: a share that is away cannot be mistaken
// for a local folder, because its path then does not exist at all.
func statFS(dir string) (fsID, bool) { return fsID{}, true }
