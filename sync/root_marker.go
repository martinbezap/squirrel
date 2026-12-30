package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"github.com/mbertschler/squirrel/config"
	"github.com/mbertschler/squirrel/keys"
	"github.com/mbertschler/squirrel/volmark"
)

// rootMarkerName is the file at the root of an encrypted destination, itself
// encrypted, that says which key file the root belongs to.
const rootMarkerName = ".squirrel-naming"

// rootMarkerNaming tells a person reading a root marker how the root's names
// are derived.
const rootMarkerNaming = "keyed-blake3-v2"

// rootMarker is the content of a root marker. Check is a name only the right
// first key derives (see namer.marker).
type rootMarker struct {
	Naming string `json:"naming"`
	Check  string `json:"check"`
}

// openedRoot is what opening a native destination's root tells about reading
// and writing it.
type openedRoot struct {
	keys  *keys.File // nil on a mirror
	names namer
	// marked reports that an encrypted root holds its root marker.
	marked bool
	// unopened is why the root marker does not open: it can't be read, it is
	// damaged, or the key file belongs to another destination.
	unopened error
}

// view is tr as the content of the root is written and read through it:
// behind the encryption on an encrypted destination.
func (o openedRoot) view(tr transport, dest *config.Destination) transport {
	if o.keys == nil {
		return tr
	}
	return sealedTransport{transport: tr, keys: o.keys, serverHashes: !readsBack(dest)}
}

// openRoot finds out what the root behind tr holds. The config and the root
// have to agree on whether it is encrypted. An encrypted root's key file is
// read, and its root marker, when it opens, has to be the one this key file
// wrote. A root without a marker that holds unencrypted packed files is
// refused.
func openRoot(ctx context.Context, dest *config.Destination, tr transport) (openedRoot, error) {
	if !dest.Encrypted() {
		if err := refuseEncryptedRoot(ctx, dest, tr); err != nil {
			return openedRoot{}, err
		}
		return openedRoot{}, refuseUnencryptedPacks(ctx, dest, tr)
	}
	k, err := readKeyFile(dest)
	if err != nil {
		return openedRoot{}, err
	}
	naming := k.NamingKey()
	o, err := openedRoot{keys: k, names: namer{key: &naming}}.readMarker(ctx, dest, tr)
	if err != nil || o.marked {
		return o, err
	}
	return o, refuseUnencryptedPacks(ctx, dest, tr)
}

func refuseEncryptedRoot(ctx context.Context, dest *config.Destination, tr transport) error {
	_, err := tr.Stat(ctx, rootMarkerName)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("destination %q: look for %s: %w", dest.Name, rootMarkerName, err)
	}
	return fmt.Errorf("destination %q: the root holds %s, so what is stored there is encrypted, and this config says `format = \"mirror\"` for it — set `format = \"encrypted\"`, or point the destination at another root: %w", dest.Name, rootMarkerName, ErrRefused)
}

func readKeyFile(dest *config.Destination) (*keys.File, error) {
	k, err := keys.Read(dest.KeyFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("destination %q is encrypted and there is no key file: save your recovery kit as %s, readable only by you. Only for a first setup, with no kit anywhere, run `squirrel key new`: %w", dest.Name, dest.KeyFile, ErrRefused)
	case err != nil:
		return nil, fmt.Errorf("destination %q: %w: %w", dest.Name, err, ErrRefused)
	}
	return k, nil
}

// readMarker reads the root marker through tr, the stored view, and fills in
// what it says about o.
func (o openedRoot) readMarker(ctx context.Context, dest *config.Destination, tr transport) (openedRoot, error) {
	stored, err := readSmallFile(ctx, tr, rootMarkerName, maxMarkerBytes)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return o, nil
	case err != nil && ctx.Err() != nil:
		return openedRoot{}, fmt.Errorf("destination %q: read %s: %w", dest.Name, rootMarkerName, err)
	}
	o.marked = true
	if err != nil {
		o.unopened = fmt.Errorf("%s could not be read: %w", rootMarkerName, err)
		return o, nil
	}
	m, err := o.parseMarker(stored)
	if err != nil {
		o.unopened = fmt.Errorf("no key in %s opens %s: either the key file belongs to another destination, or it lacks a key, which `squirrel status` then names, or the marker is damaged: %w: %w", dest.KeyFile, rootMarkerName, err, ErrRefused)
		return o, nil
	}
	if m.Check != o.names.marker() {
		return openedRoot{}, fmt.Errorf("destination %q: the first key in %s is not the one that named the files on this root, so none of them would be found; %s: %w", dest.Name, dest.KeyFile, firstKeyAdvice(dest.KeyFile, m.Check), ErrRefused)
	}
	return o, nil
}

// firstKeyAdvice is what to put right when the first key of the key file at
// path is not the one a root's marker holds check of: move the line that is
// to the top, or put this root's key file back.
func firstKeyAdvice(path, check string) string {
	content, _ := os.ReadFile(path)
	for i, line := range strings.Split(string(content), "\n") {
		alone, err := keys.Parse([]byte(line))
		if err != nil {
			continue
		}
		naming := alone.NamingKey()
		if (namer{key: &naming}).marker() == check {
			return fmt.Sprintf("the key on line %d of it did (fingerprint %s), so move that line above the other keys", i+1, alone.Fingerprints()[0])
		}
	}
	return "no other key in it did, so put the key file of this root back, from your kit"
}

func (o openedRoot) parseMarker(stored []byte) (rootMarker, error) {
	var m rootMarker
	content, err := openSealed(io.NopCloser(bytes.NewReader(stored)), o.keys.Identities())
	if err != nil {
		return m, err
	}
	data, err := io.ReadAll(content)
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(data, &m)
}

// unopenedRefusal stops a push, and a read that nothing else proves the key
// file for, over a root marker that does not open.
func (o openedRoot) unopenedRefusal(dest *config.Destination) error {
	return fmt.Errorf("destination %q: %w. If the key file is the right one and %s is damaged, move it away, keeping it, and push with --init", dest.Name, o.unopened, rootMarkerName)
}

// proveByVolumeMarker lets a root whose marker does not open be read all the
// same: tr, the encrypted view, has to open the marker of one of volumes,
// which proves the key file.
func (o openedRoot) proveByVolumeMarker(ctx context.Context, dest *config.Destination, tr transport, volumes []string) error {
	if o.unopened == nil {
		return nil
	}
	for _, v := range volumes {
		if requireVolumeMarkers(ctx, tr, dest, o.names, []string{v}) == nil {
			return nil
		}
	}
	return fmt.Errorf("destination %q: %w. No volume marker opens either, so if the key file is the right one, move %s away, keeping it, and run this again", dest.Name, o.unopened, rootMarkerName)
}

// newDestinationAdvice is how what a destination holds moves to another root.
const newDestinationAdvice = "declare a new destination under a new name with a new root, and restore offloaded files before you remove the old one"

// formatChangedAdvice joins a refusal that a mirror turned encrypted in place
// can end in.
const formatChangedAdvice = "If this destination was a mirror until now, do not reset it: set `format = \"mirror\"` again and " + newDestinationAdvice

// ensureRootMarker writes an encrypted root's missing marker under --init:
// onto a root that holds nothing, or back onto one whose volume marker this
// key file opens. Without one, a root that holds files is refused, so plain
// and encrypted files never share a root.
func (h *destinationRoot) ensureRootMarker(ctx context.Context, tr transport, init bool) error {
	found, err := firstFileOutsideStaging(ctx, tr, ".")
	if err != nil {
		return fmt.Errorf("destination %q: check whether the root is empty: %w", h.dest.Name, err)
	}
	if found == "" {
		if !init {
			return nil
		}
		return h.writeRootMarker(ctx, tr)
	}
	if !init {
		return fmt.Errorf("destination %q: the root holds files, %s among them, and no %s. If this root was pushed to before, sync a volume that is there with --init, which writes the marker back. Otherwise use a new folder as the root, on the same disk if you like, as an encrypted destination starts on an empty one. %s: %w", h.dest.Name, h.where(found), rootMarkerName, formatChangedAdvice, ErrRefused)
	}
	if err := requireVolumeMarkers(ctx, tr, h.dest, h.names, []string{h.volume}); err != nil {
		return fmt.Errorf("destination %q: the root holds files, %s among them, and no %s, which --init writes back only from a volume that was pushed there, and volume %q does not show that (%w). Sync a volume that is there with --init, or use a new folder as the root, on the same disk if you like. %s: %w", h.dest.Name, h.where(found), rootMarkerName, h.volume, err, formatChangedAdvice, ErrRefused)
	}
	return h.writeRootMarker(ctx, tr)
}

// writeRootMarker stages the root marker, then renames it into place, like
// the volume marker. A marker another push wrote in between is checked
// against this key file instead.
func (h *destinationRoot) writeRootMarker(ctx context.Context, tr transport) error {
	body, err := json.Marshal(rootMarker{Naming: rootMarkerNaming, Check: h.names.marker()})
	if err != nil {
		return fmt.Errorf("destination %q: %w", h.dest.Name, err)
	}
	staged := rootMarkerStagingName(h.volumeDir())
	if err := tr.Remove(ctx, staged); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("destination %q: clear the staged marker %s: %w", h.dest.Name, h.where(staged), err)
	}
	if err := tr.Put(ctx, staged, bytes.NewReader(body), time.Now()); err != nil {
		return fmt.Errorf("destination %q: write %s: %w", h.dest.Name, h.where(staged), err)
	}
	err = landStaged(ctx, tr, staged, rootMarkerName)
	if errors.Is(err, fs.ErrExist) {
		return h.checkRootMarker(ctx, tr)
	}
	if err != nil {
		return fmt.Errorf("destination %q: write %s: %w", h.dest.Name, h.where(rootMarkerName), err)
	}
	h.marked = true
	return nil
}

func (h *destinationRoot) checkRootMarker(ctx context.Context, tr transport) error {
	o, err := h.readMarker(ctx, h.dest, storedView(tr))
	if err != nil {
		return err
	}
	if o.unopened != nil {
		return o.unopenedRefusal(h.dest)
	}
	h.openedRoot = o
	return nil
}

// firstFileOutsideStaging names a file under dir that no staging directory
// holds, "" when there is none.
func firstFileOutsideStaging(ctx context.Context, tr transport, dir string) (string, error) {
	entries, err := tr.List(ctx, dir)
	if errors.Is(err, fs.ErrNotExist) && dir == "." {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	names := entryNames(entries)
	for _, e := range entries {
		name := path.Join(dir, e.name)
		switch {
		case appleDouble(e.name, names):
		case e.kind == kindDir && e.name == StagingDirName:
		case e.kind == kindDir:
			found, err := firstFileOutsideStaging(ctx, tr, name)
			if err != nil || found != "" {
				return found, err
			}
		default:
			return name, nil
		}
	}
	return "", nil
}

// isMarker reports whether the entry name in dir is one of squirrel's
// markers, which leave a root as empty as it was.
func isMarker(dir, name string) bool {
	return name == volmark.MarkerName || (dir == "." && name == rootMarkerName)
}
