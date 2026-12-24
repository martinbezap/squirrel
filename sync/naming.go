package sync

import (
	"encoding/hex"

	"github.com/zeebo/blake3"

	"github.com/mbertschler/squirrel/config"
)

// Artifact-name domains. Each is mixed into the keyed hash so the same
// input under two roles — a content hash and a pack key of identical
// bytes — derives two different names, keeping the objects/, packs/, and
// per-volume namespaces independent of one another.
const (
	nameDomainObject = "object"
	nameDomainPack   = "pack"
	nameDomainVolume = "volume"
)

// namer names one destination's artifacts: by a keyed BLAKE3 hash when it
// holds a naming key, by content hash otherwise.
type namer struct {
	key *[32]byte
}

// namerFor is the naming dest's artifacts are written and read under: content
// hashes, since no destination is encrypted yet.
func namerFor(*config.Destination) namer {
	return namer{}
}

// object is the basename of one content object.
func (n namer) object(contentHash []byte) string {
	if n.key == nil {
		return hex.EncodeToString(contentHash)
	}
	return n.keyedName(nameDomainObject, contentHash)
}

// pack is the basename of one pack.
func (n namer) pack(packKey []byte) string {
	if n.key == nil {
		return hex.EncodeToString(packKey)
	}
	return n.keyedName(nameDomainPack, packKey)
}

// volumeDir is the per-volume directory holding that volume's manifest
// segments, volume marker, and ride-along index snapshots.
func (n namer) volumeDir(volumeName string) string {
	if n.key == nil {
		return volumeName
	}
	return n.keyedName(nameDomainVolume, []byte(volumeName))
}

// keyedName is the lowercase hex keyed BLAKE3 of domain, a NUL separator,
// and input.
func (n namer) keyedName(domain string, input []byte) string {
	h, err := blake3.NewKeyed(n.key[:])
	if err != nil {
		panic("sync: invalid artifact naming key: " + err.Error())
	}
	material := make([]byte, 0, len(domain)+1+len(input))
	material = append(material, domain...)
	material = append(material, 0)
	material = append(material, input...)
	_, _ = h.Write(material)
	return hex.EncodeToString(h.Sum(nil))
}
