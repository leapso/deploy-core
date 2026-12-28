package core

import (
	"archive/tar"
	"io"
	"os"
)

// tarDir archives a folder as it is read, to send it as a build context. Symbolic links
// are kept as they are, never followed.
func tarDir(root string) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		err := tw.AddFS(os.DirFS(root))
		if err == nil {
			err = tw.Close()
		}
		pw.CloseWithError(err)
	}()
	return pr
}
