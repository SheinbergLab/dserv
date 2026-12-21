package main

// diskFree is unknown on Windows (-1): the resource store skips its
// free-disk floor there. Registry servers run on Linux.
func diskFree(path string) int64 { return -1 }
