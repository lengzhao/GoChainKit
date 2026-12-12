package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

const snapshotMagic = "GCKSNAP1"
const maxSnapshotField = 64 << 20

// ExportSnapshot streams one consistent ledger view. Discard output on error.
// A read transaction remains open for the duration; slow readers retain Bolt
// pages and may delay remapping. Only one export at a time is recommended.
func (s *KVStore) ExportSnapshot(ctx context.Context, out io.Writer) error {
	hash := sha256.New()
	w := io.MultiWriter(out, hash)
	write := func(data []byte) error {
		for len(data) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			n := min(len(data), 512)
			if _, err := w.Write(data[:n]); err != nil {
				return err
			}
			data = data[n:]
		}
		return nil
	}
	field := func(data []byte) error {
		if len(data) > maxSnapshotField {
			return errors.New("snapshot field exceeds 64 MiB")
		}
		var size [4]byte
		binary.BigEndian.PutUint32(size[:], uint32(len(data)))
		if err := write(size[:]); err != nil {
			return err
		}
		return write(data)
	}
	err := s.view(ctx, func(r capstorage.Reader) error {
		stream, ok := r.(capstorage.StreamingReader)
		if !ok {
			return errors.New("backend does not support streaming snapshots")
		}
		format, err := r.Get("meta", []byte("format"))
		if err != nil {
			return err
		}
		if string(format) != storageFormat {
			return fmt.Errorf("unsupported storage format %q", format)
		}
		if err := write([]byte(snapshotMagic)); err != nil {
			return err
		}
		if err := field([]byte(storageFormat)); err != nil {
			return err
		}
		names, err := r.Namespaces()
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := write([]byte{1}); err != nil {
				return err
			}
			if err := field([]byte(name)); err != nil {
				return err
			}
			if err := stream.StreamScan(name, nil, func(k, v []byte) error {
				if err := write([]byte{2}); err != nil {
					return err
				}
				if err := field(k); err != nil {
					return err
				}
				return field(v)
			}); err != nil {
				return err
			}
		}
		return write([]byte{0})
	})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	n, err := out.Write(hash.Sum(nil))
	if err == nil && n != sha256.Size {
		return io.ErrShortWrite
	}
	return err
}

// RestoreSnapshot validates framing/checksum, protocol and VerifyAll before
// publishing a new Bolt file. Existing destinations are never replaced.
func RestoreSnapshot(ctx context.Context, input io.Reader, path string, deps KVDeps) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("destination already exists: %s", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	hash := sha256.New()
	r := io.TeeReader(input, hash)
	read := func(data []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := io.ReadFull(r, data)
		return err
	}
	field := func() ([]byte, error) {
		var size [4]byte
		if err := read(size[:]); err != nil {
			return nil, err
		}
		n := binary.BigEndian.Uint32(size[:])
		if n > maxSnapshotField {
			return nil, errors.New("snapshot field exceeds 64 MiB")
		}
		data := make([]byte, int(n))
		if err := read(data); err != nil {
			return nil, err
		}
		return data, nil
	}
	magic := make([]byte, len(snapshotMagic))
	if err := read(magic); err != nil {
		return err
	}
	if string(magic) != snapshotMagic {
		return errors.New("invalid snapshot header or version")
	}
	headerFormat, err := field()
	if err != nil {
		return err
	}
	// Format-3 and format-4 snapshots are restored and upgraded in place to
	// the current format before the audit (snapshotUpgrade).
	switch string(headerFormat) {
	case storageFormat, "3", "4":
	default:
		return errors.New("unsupported snapshot storage format")
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".gck-restore-*.db")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Close(); err != nil {
		return err
	}
	b, err := backend.NewBolt(backend.BoltConfig{Path: tmp})
	if err != nil {
		return err
	}
	db, err := b.Open(ctx)
	if err != nil {
		return err
	}
	// Bound import transactions to 4 MiB (plus one field); Bolt copies each
	// entry into its transaction, so a single whole-archive transaction is avoided.
	type entry struct {
		namespace string
		k, v      []byte
		create    bool
	}
	var batch []entry
	size := 0
	flush := func() error {
		err := db.Update(ctx, func(w capstorage.Writer) error {
			for _, e := range batch {
				if e.create {
					if err := w.CreateNamespace(e.namespace); err != nil {
						return err
					}
				} else if err := w.Put(e.namespace, e.k, e.v); err != nil {
					return err
				}
			}
			return nil
		})
		batch = nil
		size = 0
		return err
	}
	parse := func() error {
		var namespace, lastNS string
		var lastKey []byte
		for {
			var kind [1]byte
			if err := read(kind[:]); err != nil {
				return err
			}
			switch kind[0] {
			case 0:
				if err := flush(); err != nil {
					return err
				}
				expected := hash.Sum(nil)
				actual := make([]byte, sha256.Size)
				if _, err := io.ReadFull(input, actual); err != nil {
					return err
				}
				if !bytes.Equal(expected, actual) {
					return errors.New("snapshot checksum mismatch")
				}
				var extra [1]byte
				n, err := io.ReadFull(input, extra[:])
				if n != 0 || err != io.EOF {
					return errors.New("trailing snapshot data")
				}
				return nil
			case 1:
				name, err := field()
				if err != nil {
					return err
				}
				namespace = string(name)
				if namespace == "" || namespace <= lastNS {
					return errors.New("invalid snapshot namespace order")
				}
				lastNS = namespace
				lastKey = nil
				batch = append(batch, entry{namespace: namespace, create: true})
				size += len(name) + 64
			case 2:
				if namespace == "" {
					return errors.New("snapshot entry without namespace")
				}
				k, err := field()
				if err != nil {
					return err
				}
				v, err := field()
				if err != nil {
					return err
				}
				if len(k) == 0 || (lastKey != nil && bytes.Compare(k, lastKey) <= 0) {
					return errors.New("invalid snapshot key order")
				}
				lastKey = k
				batch = append(batch, entry{namespace: namespace, k: k, v: v})
				size += len(k) + len(v) + 64
			default:
				return errors.New("unknown snapshot record")
			}
			if size >= 4<<20 {
				if err := flush(); err != nil {
					return err
				}
			}
		}
	}
	err = parse()
	if err == nil {
		err = db.View(ctx, func(r capstorage.Reader) error {
			format, e := r.Get("meta", []byte("format"))
			if e != nil {
				return fmt.Errorf("snapshot missing ledger metadata: %w", e)
			}
			if !bytes.Equal(format, headerFormat) {
				return errors.New("snapshot ledger format mismatch")
			}
			return nil
		})
	}
	if err == nil && string(headerFormat) != storageFormat {
		err = db.Update(ctx, func(w capstorage.Writer) error {
			if err := snapshotUpgrade(ctx, w, string(headerFormat)); err != nil {
				return fmt.Errorf("upgrade format-%s snapshot: %w", headerFormat, err)
			}
			return w.Put("meta", []byte("format"), []byte(storageFormat))
		})
	}
	if err := errors.Join(err, db.Close()); err != nil {
		return err
	}
	deps.Backend = b
	ledger, err := NewKV(KVConfig{}, deps)
	if err != nil {
		return err
	}
	if err := ledger.Start(ctx); err != nil {
		return fmt.Errorf("snapshot recovery: %w", err)
	}
	if err := errors.Join(ledger.VerifyAll(ctx), ledger.Stop(context.Background())); err != nil {
		return fmt.Errorf("snapshot audit: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Link(tmp, path); err != nil {
		return fmt.Errorf("publish snapshot: %w", err)
	}
	return nil
}

// snapshotUpgrade converts a restored format-3 or format-4 database to the
// current format in place: format 3 derives the branch index (format 4), and
// both check and drop the branch records (format 5). Linear ledgers have
// neither and only change the format marker.
func snapshotUpgrade(ctx context.Context, w capstorage.Writer, from string) error {
	if from == "3" {
		for _, ns := range []string{linksNS, canonicalNS} {
			if has, err := w.HasNamespace(ns); err != nil {
				return err
			} else if has {
				return fmt.Errorf("format-3 snapshot has a %s namespace", ns)
			}
		}
		if _, err := buildBranchIndex(ctx, w, w); err != nil {
			return err
		}
	}
	_, err := dropBranchRecords(ctx, w)
	return err
}

// RestoreSnapshot uses the same protocol, policy and body dependencies as this
// unstarted ledger without opening or modifying its configured backend.
func (s *KVStore) RestoreSnapshot(ctx context.Context, r io.Reader, path string) error {
	deps := KVDeps{Protocol: s.p, Policy: s.policy}
	if s.body != nil {
		deps.Archive = s.body.archive
		deps.Materializer = s.body.materializer
	}
	return RestoreSnapshot(ctx, r, path, deps)
}
