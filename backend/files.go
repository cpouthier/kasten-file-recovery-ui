package main

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/pkg/sftp"
)

type fileEntry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Type    string    `json:"type"` // file, dir, link, other
	Size    int64     `json:"size"`
	Mode    string    `json:"mode"`
	ModTime time.Time `json:"modTime"`
	UID     uint32    `json:"uid"`
	GID     uint32    `json:"gid"`
	Link    string    `json:"link,omitempty"`
}

// cleanRel normalises a path relative to the volume root, it always starts
// with "/" and can never climb above the root.
func cleanRel(p string) string { return path.Clean("/" + p) }

// volumeRoot is where Veeam Kasten exposes the volume on the SFTP server:
// <restore point>/<pvc>. It is relative to the SFTP home directory.
func (sess *session) volumeRoot() string { return sess.RestorePoint + "/" + sess.PVC }

func (sess *session) remote(rel string) string {
	rel = cleanRel(rel)
	if rel == "/" {
		return sess.volumeRoot()
	}
	return sess.volumeRoot() + rel
}

func fileType(m os.FileMode) string {
	switch {
	case m.IsDir():
		return "dir"
	case m&os.ModeSymlink != 0:
		return "link"
	case m.IsRegular():
		return "file"
	}
	return "other"
}

func entryFrom(fi os.FileInfo, rel string) fileEntry {
	e := fileEntry{
		Name: fi.Name(), Path: rel, Type: fileType(fi.Mode()),
		Size: fi.Size(), Mode: fi.Mode().String(), ModTime: fi.ModTime(),
	}
	if st, ok := fi.Sys().(*sftp.FileStat); ok {
		e.UID, e.GID = st.UID, st.GID
	}
	return e
}

func listDir(c *sftp.Client, sess *session, rel string) ([]fileEntry, error) {
	rel = cleanRel(rel)
	infos, err := c.ReadDir(sess.remote(rel))
	if err != nil {
		return nil, err
	}
	out := make([]fileEntry, 0, len(infos))
	for _, fi := range infos {
		e := entryFrom(fi, path.Join(rel, fi.Name()))
		if e.Type == "link" {
			e.Link, _ = c.ReadLink(sess.remote(e.Path))
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Type == "dir") != (out[j].Type == "dir") {
			return out[i].Type == "dir"
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

// planItem is one entry to put in a tar stream, in extraction order.
type planItem struct {
	rel  string
	fi   os.FileInfo
	link string
}

type plan struct {
	items   []planItem
	files   int
	bytes   int64
	skipped []string
}

// buildPlan walks the selected paths. With parents, the ancestors of each
// selected path are added first so that a restore into a new folder keeps
// the original tree, owners and permissions.
func buildPlan(ctx context.Context, c *sftp.Client, sess *session, rels []string, parents bool) (*plan, error) {
	p := &plan{}
	seen := map[string]bool{}
	add := func(rel string, fi os.FileInfo) {
		if seen[rel] {
			return
		}
		seen[rel] = true
		it := planItem{rel: rel, fi: fi}
		switch fileType(fi.Mode()) {
		case "other":
			p.skipped = append(p.skipped, rel)
			return
		case "link":
			it.link, _ = c.ReadLink(sess.remote(rel))
		case "file":
			p.files++
			p.bytes += fi.Size()
		}
		p.items = append(p.items, it)
	}
	for _, rel := range rels {
		rel = cleanRel(rel)
		if parents {
			dirs := []string{}
			for d := path.Dir(rel); d != "/"; d = path.Dir(d) {
				dirs = append([]string{d}, dirs...)
			}
			for _, d := range dirs {
				if !seen[d] {
					fi, err := c.Lstat(sess.remote(d))
					if err != nil {
						return nil, fmt.Errorf("%s: %w", d, err)
					}
					add(d, fi)
				}
			}
		}
		fi, err := c.Lstat(sess.remote(rel))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rel, err)
		}
		if !fi.IsDir() {
			add(rel, fi)
			continue
		}
		root := sess.remote(rel)
		w := c.Walk(root)
		for w.Step() {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err := w.Err(); err != nil {
				return nil, fmt.Errorf("%s: %w", w.Path(), err)
			}
			sub := strings.TrimPrefix(w.Path(), sess.volumeRoot())
			add(cleanRel(sub), w.Stat())
		}
	}
	return p, nil
}

type countingWriter struct {
	w  io.Writer
	fn func(int64)
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.fn(int64(n))
	return n, err
}

// writeTar streams the plan as a tar archive. nameOf maps a volume path to
// the archive name, an empty name leaves the entry out (the volume root, or
// a directory above the mounted subPath).
func writeTar(ctx context.Context, c *sftp.Client, sess *session, p *plan, nameOf func(string) string, w io.Writer, onFile func(), onBytes func(int64)) error {
	tw := tar.NewWriter(w)
	body := &countingWriter{w: tw, fn: onBytes}
	for _, it := range p.items {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := nameOf(it.rel)
		if name == "" {
			continue
		}
		hdr, err := tar.FileInfoHeader(it.fi, it.link)
		if err != nil {
			return fmt.Errorf("%s: %w", it.rel, err)
		}
		hdr.Name = name
		if it.fi.IsDir() {
			hdr.Name += "/"
		}
		hdr.Uname, hdr.Gname = "", ""
		if st, ok := it.fi.Sys().(*sftp.FileStat); ok {
			hdr.Uid, hdr.Gid = int(st.UID), int(st.GID)
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		f, err := c.Open(sess.remote(it.rel))
		if err != nil {
			return fmt.Errorf("%s: %w", it.rel, err)
		}
		n, err := io.Copy(body, f)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", it.rel, err)
		}
		if n != hdr.Size {
			return fmt.Errorf("%s: read %d bytes, expected %d", it.rel, n, hdr.Size)
		}
		if onFile != nil {
			onFile()
		}
	}
	return tw.Close()
}
