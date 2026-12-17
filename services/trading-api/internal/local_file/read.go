package local_file

import (
	"errors"
	"io"
	"os"
)

// ReadBounded reads a regular file. It leaves one extra byte for the caller's
// parser to detect a file that grows past the limit during the read.
func ReadBounded(path, description string, maxSize int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSize {
		return nil, errors.New(description + " must be a bounded regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("open " + description + " failed")
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxSize+1))
	if err != nil {
		return nil, errors.New("read " + description + " failed")
	}
	return raw, nil
}
