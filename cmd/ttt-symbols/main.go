package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/eugenioenko/ttt/internal/symbolserver"
)

func main() {
	cacheDir, err := os.UserCacheDir()
	if err == nil {
		cacheDir = filepath.Join(cacheDir, "ttt-symbols")
	} else {
		cacheDir = ""
	}
	if err := symbolserver.Serve(os.Stdin, os.Stdout, cacheDir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
