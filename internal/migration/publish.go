package migration

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
)

// PublicationDurabilityError means the final file exists but syncing its parent
// failed. It must be retained; operators decide whether to reuse it after verify.
type PublicationDurabilityError struct {
	Path string
	Err  error
}

func (e *PublicationDurabilityError) Error() string {
	return fmt.Sprintf("published %s but parent sync failed: %v", e.Path, e.Err)
}
func (e *PublicationDurabilityError) Unwrap() error { return e.Err }

type publication struct {
	file *os.File
	// dir is the output's parent directory as it was checked. The partial
	// file is created, renamed and removed inside it, and it is the directory
	// that is synced. root is the same directory for the calls that take one.
	dir                    *os.File
	root                   *os.Root
	name, base             string // partial and final file names inside dir
	partial, final, parent string
	parentInfo             os.FileInfo
	published              bool
}

// newPublication creates the partial output file. The output must lie outside
// the directory the source was opened on: the guard takes that pinned
// directory, not the operator's path, which can name another directory by now.
// The output's parent is opened once. The directory that is checked is the one
// every later step works in, whatever its path names afterwards.
func newPublication(source *sourceDir, output string) (*publication, error) {
	p, err := checkOutput(source, output)
	if err != nil {
		return nil, err
	}
	if err := p.create(); err != nil {
		return nil, errors.Join(err, p.release())
	}
	return p, nil
}

// checkOutput opens the output's parent directory and checks that it lies
// outside the source and that the output does not exist in it yet.
func checkOutput(source *sourceDir, output string) (_ *publication, err error) {
	// Split, not Dir and Base: those clean the path, which drops ".." by name
	// and turns a path that ends in a separator into a file name.
	dir, base := filepath.Split(output)
	if base == "" {
		return nil, fmt.Errorf("output %q names a directory, not a file", output)
	}
	if dir == "" {
		dir = "."
	}
	parent, err := resolveDir(dir)
	if err != nil {
		return nil, err
	}
	p := &publication{base: base, parent: parent, final: filepath.Join(parent, base)}
	defer func() {
		if err != nil {
			err = errors.Join(err, p.release())
		}
	}()
	if p.dir, err = os.Open(parent); err != nil {
		return nil, err
	}
	if p.root, err = os.OpenRoot(parent); err != nil {
		return nil, err
	}
	if p.parentInfo, err = p.dir.Stat(); err != nil {
		return nil, err
	}
	if opened, err := p.root.Stat("."); err != nil || !os.SameFile(p.parentInfo, opened) {
		return nil, errors.Join(errors.New("output parent changed while it was opened"), err)
	}
	inside, err := source.holds(p.dir)
	if err != nil {
		return nil, err
	}
	if inside {
		return nil, errors.New("output must be outside source")
	}
	if _, err := p.root.Lstat(base); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return nil, errors.New("output already exists")
		}
		return nil, err
	}
	return p, nil
}

// create creates the partial file inside the checked directory.
func (p *publication) create() (err error) {
	p.file, p.name, err = createPartial(p.root, "."+p.base+".partial-")
	p.partial = filepath.Join(p.parent, p.name)
	return err
}

// createPartial creates a new file with a random suffix inside root.
func createPartial(root *os.Root, prefix string) (*os.File, string, error) {
	for range 10000 {
		name := prefix + strconv.FormatUint(uint64(rand.Uint32()), 10)
		f, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if !errors.Is(err, os.ErrExist) {
			return f, name, err
		}
	}
	return nil, "", errors.New("no free partial file name")
}

// release closes the handles of the output's parent directory.
func (p *publication) release() error {
	var err error
	if p.root != nil {
		err = p.root.Close()
		p.root = nil
	}
	if p.dir != nil {
		err = errors.Join(err, p.dir.Close())
		p.dir = nil
	}
	return err
}

func (p *publication) abort() error {
	var err error
	if p.file != nil {
		err = p.file.Close()
		p.file = nil
	}
	if p.root == nil {
		return err
	}
	if !p.published {
		removeErr := p.root.Remove(p.name)
		if !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	return errors.Join(err, p.release())
}
func (p *publication) close() error {
	if p.file == nil {
		return nil
	}
	err := p.file.Sync()
	err = errors.Join(err, p.file.Close())
	p.file = nil
	return err
}

// syncDir makes the entries of an open directory durable.
func syncDir(dir *os.File) error { return dir.Sync() }

// publish gives the partial file its final name. The path must still name the
// directory that was checked, so the file appears where the operator asked for
// it. The rename and the sync then go through that directory's handle: the
// file cannot land anywhere else, whatever the path names during the calls.
// The directory handles are released here, so a failure to close them is
// reported with the sync and not after the run was reported complete.
func (p *publication) publish(rename func(dir *os.File, from, to string) error, syncParent func(dir *os.File) error) error {
	info, err := os.Stat(p.parent)
	if err != nil {
		return err
	}
	if !os.SameFile(p.parentInfo, info) {
		return errors.New("output parent changed")
	}
	if err := rename(p.dir, p.name, p.base); err != nil {
		return err
	}
	p.published = true
	if err := errors.Join(syncParent(p.dir), p.release()); err != nil {
		return &PublicationDurabilityError{p.final, err}
	}
	return nil
}
