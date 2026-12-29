package webhook

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// Vault keeps the library key out of SQLite and its journals. The opaque
// receiver ID authenticates the association between a rule and its settings.
type Vault struct {
	dir string
	mu  sync.Mutex
	key cipher.AEAD
}

func NewVault(dir string) *Vault { return &Vault{dir: dir} }

func (v *Vault) Seal(ref string, target Target, first bool) ([]byte, error) {
	key, err := v.load(first)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal([2]string{target.url, string(target.secret)})
	if err != nil {
		return nil, err
	}
	return key.Seal(nil, nil, raw, []byte(ref)), nil
}

func (v *Vault) Open(ref string, data []byte) (Target, error) {
	key, err := v.load(false)
	if err != nil {
		return Target{}, err
	}
	raw, err := key.Open(nil, nil, data, []byte(ref))
	if err != nil {
		return Target{}, err
	}
	var fields [2]string
	if err := json.Unmarshal(raw, &fields); err != nil {
		return Target{}, errors.New("Invalid saved webhook")
	}
	// Reapply the current build's URL policy, including fixture isolation.
	return NewTarget(fields[0], fields[1])
}

const keySize = 32

// Only the first save can create a key. Opening a restored library without
// its key must leave the existing receivers and their queued events intact.
func (v *Vault) load(create bool) (cipher.AEAD, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.key != nil {
		return v.key, nil
	}
	path := filepath.Join(v.dir, "webhook.key")
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) && create {
		if err := createKey(path); err != nil {
			return nil, err
		}
		f, err = os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != keySize {
		return nil, errors.New("Invalid webhook key or permissions")
	}
	var raw [keySize]byte
	if _, err = io.ReadFull(f, raw[:]); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(raw[:])
	if err != nil {
		return nil, err
	}
	v.key, err = cipher.NewGCMWithRandomNonce(block)
	return v.key, err
}

// Publish a complete owner-only key before committing any encrypted rows.
// The library lock serializes creation. Linking never overwrites a restored key.
func createKey(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	tmp := filepath.Join(dir.Name(), "webhook-pending.key")
	if err := unix.Unlink(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	var raw [keySize]byte
	rand.Read(raw[:])
	if _, err = f.Write(raw[:]); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Link(tmp, path); err != nil {
		return err
	}
	if err := os.Remove(tmp); err != nil {
		return err
	}
	return dir.Sync()
}
