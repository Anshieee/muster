package accountfolder

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A new account is signed in to in a folder that is not yet an account
// (muster #794). Its name begins with a dot, which no account folder's may, so
// it is never listed, never synced and never given to a session, also after a
// restart. It is inside the root, so the sandbox keeps sessions out of it as out
// of any account, and it is on the same filesystem, so listing it is one rename.

// stagingPrefix begins the name of a folder an account is being signed in to.
const stagingPrefix = ".adding-"

// Staging is the path of the staging folder named by nonce, or "".
func (f *Folders) Staging(nonce string) string {
	if f == nil || !validName(nonce) {
		return ""
	}
	return filepath.Join(f.o.Root, stagingPrefix+nonce)
}

func (f *Folders) isStaging(path string) bool {
	return f != nil && filepath.Dir(path) == f.o.Root && strings.HasPrefix(filepath.Base(path), stagingPrefix)
}

func (f *Folders) isAccount(path string) bool {
	return f != nil && filepath.Dir(path) == f.o.Root && validName(filepath.Base(path))
}

// Stage makes the staging folder ready for a sign-in: the links and a state
// file without an identity, as Prepare makes an account folder.
func (f *Folders) Stage(path string) error {
	if !f.isStaging(path) {
		return errors.New("not a staging folder")
	}
	_, err := f.Prepare(path)
	return err
}

// Publish renames a staging folder to the account folder name, and returns its
// path. An existing entry under that name is never replaced.
func (f *Folders) Publish(staged, name string) (string, error) {
	if !f.isStaging(staged) || !validName(name) {
		return "", errors.New("not a staging folder, or not a usable account folder name")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	to := filepath.Join(f.o.Root, name)
	// A rename onto an empty directory succeeds, so ask first.
	switch _, err := os.Lstat(to); {
	case err == nil:
		return "", fmt.Errorf("an account folder named %q already exists", name)
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	if err := os.Rename(staged, to); err != nil {
		return "", err
	}
	return to, nil
}

// ReplaceSignIn moves the sign-in of a staging folder over the one an account
// folder holds, in one rename. Nothing else of the account folder is touched,
// so what runs on it stays where it is.
func (f *Folders) ReplaceSignIn(staged, account string) error {
	if !f.isStaging(staged) || !f.isAccount(account) {
		return errors.New("not a staging folder and an account folder")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if info, err := os.Lstat(account); err != nil {
		return err
	} else if !info.IsDir() {
		return errors.New("the account folder is a link or a file")
	}
	if !SignInStored(staged) {
		return errors.New("the staging folder holds no sign-in")
	}
	to := SignInFileIn(account)
	switch info, err := os.Lstat(to); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case !info.Mode().IsRegular():
		return errors.New("the account's sign-in is a link or not a plain file")
	}
	// The file's time is what says the account was signed in again, so it is
	// when the sign-in was put in place, not when the CLI wrote it.
	now := time.Now()
	if err := os.Chtimes(SignInFileIn(staged), now, now); err != nil {
		return err
	}
	return os.Rename(SignInFileIn(staged), to)
}

// SignInStored says whether the folder at dir holds a sign-in file of its own: a
// plain file with something in it.
func SignInStored(dir string) bool {
	info, err := os.Lstat(SignInFileIn(dir))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

// Discard removes a staging folder. Its links are removed, never followed. A
// folder that is already gone is no error.
func (f *Folders) Discard(staged string) error {
	if !f.isStaging(staged) {
		return errors.New("not a staging folder")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return os.RemoveAll(staged)
}

// Staged lists the staging folders there are.
func (f *Folders) Staged() ([]string, error) {
	if f == nil {
		return nil, nil
	}
	entries, err := os.ReadDir(f.o.Root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if path := filepath.Join(f.o.Root, e.Name()); f.isStaging(path) {
			out = append(out, path)
		}
	}
	return out, nil
}

// StateFile is the default folder's state file, or "".
func (f *Folders) StateFile() string {
	if f == nil {
		return ""
	}
	return f.o.StateFile
}
