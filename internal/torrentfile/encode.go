package torrentfile

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
)

// raw is a pre-encoded value written through verbatim. It is how the info
// dictionary is copied byte-for-byte when nothing inside it changed, which
// is the only way to keep the infohash.
type raw []byte

// RewriteOptions describes a .torrent rewritten for another tracker.
//
// Setting Source or Private edits the info dictionary, which **changes the
// infohash**. That is usually the intent — many trackers require a hash
// unique to them — but it means the result is a different torrent, not the
// same one with a new announce.
type RewriteOptions struct {
	// Announce replaces the announce URL and the announce-list. Empty
	// leaves the torrent with no announce at all, which most trackers fill
	// in themselves on upload.
	Announce []string
	// Source sets info.source, the field trackers use to force a unique
	// infohash.
	Source string
	// Private sets info.private. Nil leaves it as it was.
	Private *bool
	// Comment and CreatedBy are cosmetic and live outside the info dict,
	// so they never affect the infohash.
	Comment   string
	CreatedBy string
}

// Rewritten is the result of a rewrite.
type Rewritten struct {
	Data []byte
	// InfoHash is the hash of the *rewritten* torrent.
	InfoHash string
	// PreviousInfoHash is what it was before.
	PreviousInfoHash string
	// InfoChanged reports whether the info dictionary was edited, and so
	// whether this is a different torrent from the one that went in.
	InfoChanged bool
}

// Rewrite produces a .torrent for another tracker.
//
// When nothing inside the info dictionary changes, its original bytes are
// spliced through untouched: re-encoding would normalise key order and
// silently change the infohash. When something does change, the dictionary
// is re-encoded canonically and the new hash is returned, because that is
// the point of the change.
func Rewrite(data []byte, opt RewriteOptions) (Rewritten, error) {
	var out Rewritten

	root, info, span, err := decode(data)
	if err != nil {
		return out, err
	}
	previous := sha1.Sum(data[span[0]:span[1]])
	out.PreviousInfoHash = hex.EncodeToString(previous[:])

	next := make(map[string]any, len(root)+2)
	for key, value := range root {
		next[key] = value
	}

	// The old announce must go even when no new one is supplied: shipping
	// a torrent that still announces to the tracker it came from would
	// leak that tracker's passkey to whoever downloads it.
	delete(next, "announce")
	delete(next, "announce-list")
	if len(opt.Announce) > 0 {
		next["announce"] = opt.Announce[0]
		tiers := make([]any, 0, len(opt.Announce))
		for _, url := range opt.Announce {
			tiers = append(tiers, []any{url})
		}
		next["announce-list"] = tiers
	}

	if opt.Comment != "" {
		next["comment"] = opt.Comment
	}
	if opt.CreatedBy != "" {
		next["created by"] = opt.CreatedBy
	}

	out.InfoChanged = opt.Source != "" || opt.Private != nil
	if !out.InfoChanged {
		next["info"] = raw(data[span[0]:span[1]])
		out.InfoHash = out.PreviousInfoHash
	} else {
		edited := make(map[string]any, len(info)+2)
		for key, value := range info {
			edited[key] = value
		}
		if opt.Source != "" {
			edited["source"] = opt.Source
		}
		if opt.Private != nil {
			var private int64
			if *opt.Private {
				private = 1
			}
			edited["private"] = private
		}

		var encoded bytes.Buffer
		if err := encode(&encoded, edited); err != nil {
			return out, fmt.Errorf("re-encoding the info dictionary: %w", err)
		}
		sum := sha1.Sum(encoded.Bytes())
		out.InfoHash = hex.EncodeToString(sum[:])
		next["info"] = raw(encoded.Bytes())
	}

	var buf bytes.Buffer
	if err := encode(&buf, next); err != nil {
		return out, fmt.Errorf("encoding the torrent: %w", err)
	}
	out.Data = buf.Bytes()

	// Cheap self-check: the thing we just produced must parse back to the
	// hash we claim it has. A rewriter that silently emits something
	// unreadable would be discovered by a tracker, not by us.
	check, err := Parse(out.Data)
	if err != nil {
		return out, fmt.Errorf("rewritten torrent does not parse: %w", err)
	}
	if check.InfoHash != out.InfoHash {
		return out, fmt.Errorf("rewritten torrent hashes to %s, expected %s",
			check.InfoHash, out.InfoHash)
	}
	return out, nil
}

// encode writes a value as bencode.
//
// Dictionary keys are sorted bytewise, which is what the format requires
// and what makes the encoding canonical — two encoders that disagree on
// key order would produce two different infohashes for the same torrent.
func encode(buf *bytes.Buffer, value any) error {
	switch v := value.(type) {
	case raw:
		buf.Write(v)
	case string:
		buf.WriteString(strconv.Itoa(len(v)))
		buf.WriteByte(':')
		buf.WriteString(v)
	case []byte:
		buf.WriteString(strconv.Itoa(len(v)))
		buf.WriteByte(':')
		buf.Write(v)
	case int64:
		buf.WriteByte('i')
		buf.WriteString(strconv.FormatInt(v, 10))
		buf.WriteByte('e')
	case int:
		return encode(buf, int64(v))
	case []any:
		buf.WriteByte('l')
		for _, item := range v {
			if err := encode(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
	case []string:
		buf.WriteByte('l')
		for _, item := range v {
			if err := encode(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)

		buf.WriteByte('d')
		for _, key := range keys {
			if err := encode(buf, key); err != nil {
				return err
			}
			if err := encode(buf, v[key]); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
	default:
		return fmt.Errorf("cannot bencode %T", value)
	}
	return nil
}
