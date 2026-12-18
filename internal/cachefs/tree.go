// Package cachefs provides bounded, no-follow traversal of private managed caches.
package cachefs

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/zekihan/git-mirrorer/internal/safepath"
)

// ErrFileChanged reports replacement of a regular file by another trusted
// regular file. Read-only accounting may retry the entire walk on this error;
// callers that mutate the tree must still fail closed.
var ErrFileChanged = errors.New("cache file identity changed")

// Walk streams batches, with a fixed depth limit and a caller-supplied entry
// limit/deadline. visit runs after directory children, allowing bounded cleanup.
// The caller must exclude concurrent hostile local writers from the managed tree.
func Walk(ctx context.Context, path string, maxEntries int64, visit func(string, os.FileInfo) error) (int64, error) {
	return walk(ctx, path, maxEntries, visit, nil, false)
}

func walk(ctx context.Context, path string, maxEntries int64, visit func(string, os.FileInfo) error, afterLstat func(string) error, tighten bool) (int64, error) {
	var entriesSeen int64
	root, err := safepath.Open(path, false)
	if err != nil {
		return 0, err
	}
	defer func() { _ = root.Close() }()
	var walk func(*os.Root, string, int) error
	walk = func(root *os.Root, path string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > 128 {
			return errors.New("cache directory depth limit exceeded")
		}
		dir, err := root.Open(".")
		if err != nil {
			return err
		}
		defer dir.Close()
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			entries, readErr := dir.ReadDir(128)
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				entriesSeen++
				if entriesSeen > maxEntries {
					return errors.New("cache entry budget exceeded")
				}
				child := filepath.Join(path, entry.Name())
				info, err := root.Lstat(entry.Name())
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
				if info.Mode()&os.ModeSymlink != 0 {
					return errors.New("symlinked cache entry")
				}
				if afterLstat != nil {
					if err := afterLstat(child); err != nil {
						return err
					}
				}
				if info.IsDir() {
					childRoot, err := root.OpenRoot(entry.Name())
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					if err != nil {
						return err
					}
					childDir, err := childRoot.Open(".")
					if err != nil {
						_ = childRoot.Close()
						return err
					}
					opened, err := childDir.Stat()
					if err == nil && tighten && os.SameFile(info, opened) {
						opened, err = tightenOpened(childDir, opened)
					}
					childDir.Close()
					if err != nil || !os.SameFile(info, opened) {
						_ = childRoot.Close()
						return errors.New("cache directory identity changed")
					}
					err = safepath.Trusted(opened, false)
					if err == nil {
						err = walk(childRoot, child, depth+1)
					}
					_ = childRoot.Close()
					if err != nil {
						if errors.Is(err, os.ErrNotExist) {
							continue
						}
						return err
					}
				} else {
					if !info.Mode().IsRegular() {
						return errors.New("cache contains a special file")
					}
					file, err := root.OpenFile(entry.Name(), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					if err != nil {
						return err
					}
					opened, err := file.Stat()
					if err == nil && tighten && os.SameFile(info, opened) && opened.Mode().IsRegular() {
						opened, err = tightenOpened(file, opened)
					}
					file.Close()
					if err != nil {
						return err
					}
					if !opened.Mode().IsRegular() {
						return errors.New("cache contains a special file")
					}
					if err := safepath.Trusted(opened, false); err != nil {
						return err
					}
					if !os.SameFile(info, opened) {
						return ErrFileChanged
					}
					info = opened
				}
				if visit != nil {
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := visit(child, info); err != nil {
						return err
					}
				}
			}
			if errors.Is(readErr, io.EOF) {
				return ctx.Err()
			}
			if readErr != nil {
				return readErr
			}
		}
	}
	err = walk(root, path, 0)
	return entriesSeen, err
}

// RemoveTree stops on the deadline or entry budget. A partially removed tree is
// left for explicit operator recovery instead of unbounded background cleanup.
func RemoveTree(ctx context.Context, path string, maxEntries int64) error {
	_, err := Walk(ctx, path, maxEntries, func(path string, _ os.FileInfo) error { return os.Remove(path) })
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Remove(path)
}

// Tighten removes group and other write permission from entries created by
// the current user under path, using the same bounded, no-follow traversal as
// Walk (entry, depth and deadline limits). Permissions are changed through
// open descriptors after identity checks. Entries owned by others, symlinks and
// special files are left alone and rejected by the walk.
func Tighten(ctx context.Context, path string, maxEntries int64) error {
	_, err := walk(ctx, path, maxEntries, nil, nil, true)
	return err
}

func tightenOpened(f *os.File, before os.FileInfo) (os.FileInfo, error) {
	st, ok := before.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() || before.Mode().Perm()&0o022 == 0 {
		return before, nil
	}
	if err := f.Chmod(before.Mode().Perm() &^ 0o022); err != nil {
		return nil, err
	}
	return f.Stat()
}
