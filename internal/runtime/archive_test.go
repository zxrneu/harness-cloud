package runtime

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type tarEntrySpec struct {
	hdr  tar.Header
	body []byte
}

func buildTarGz(t *testing.T, entries []tarEntrySpec) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := e.hdr
		if hdr.Typeflag == tar.TypeReg && hdr.Size == 0 {
			hdr.Size = int64(len(e.body))
		}
		if hdr.Mode == 0 {
			if hdr.Typeflag == tar.TypeDir {
				hdr.Mode = 0o755
			} else {
				hdr.Mode = 0o644
			}
		}
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatalf("WriteHeader(%q): %v", hdr.Name, err)
		}
		if len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatalf("Write(%q): %v", hdr.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tw.Close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gz.Close: %v", err)
	}
	return buf.Bytes()
}

// buildRawTarBlock builds a valid 512-byte ustar header block for crafting raw/legacy or PAX test fixtures.
func buildRawTarBlock(name string, typeflag byte, size int64) [512]byte {
	var blk [512]byte
	copy(blk[0:100], name)
	copy(blk[100:108], "0000644\x00")
	copy(blk[108:116], "0000000\x00")
	copy(blk[116:124], "0000000\x00")
	if size >= 0 {
		copy(blk[124:136], fmt.Sprintf("%011o\x00", size))
	} else {
		copy(blk[124:136], "00000000000\x00")
	}
	copy(blk[136:148], "00000000000\x00")
	for i := 148; i < 156; i++ {
		blk[i] = ' '
	}
	blk[156] = typeflag
	copy(blk[257:263], "ustar\x00")
	copy(blk[263:265], "00")

	var sum int
	for _, b := range blk {
		sum += int(b)
	}
	copy(blk[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return blk
}

func formatPAXRecord(key, value string) string {
	rest := " " + key + "=" + value + "\n"
	n := len(rest) + 1
	for {
		rec := fmt.Sprintf("%d%s", n, rest)
		if len(rec) == n {
			return rec
		}
		n = len(rec)
	}
}

func gzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		t.Fatalf("gz.Write: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gz.Close: %v", err)
	}
	return buf.Bytes()
}

func TestArchiveDirAndExtractTarGzRoundTrip(t *testing.T) {
	src := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("do-not-export"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}

	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(src, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	mustWrite("config.yml", "mode: cloud\n")
	mustWrite("nested/dir/state.json", `{"ok":true}`)
	mustWrite("cache/skip-me.bin", "cached")
	mustWrite("skip-single.tmp", "temp")

	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(src, "file-link")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(src, "dir-link")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	var archive bytes.Buffer
	err := ArchiveDir(src, &archive, func(slashRel string, _ os.FileInfo) bool {
		return slashRel == "cache" || strings.HasPrefix(slashRel, "cache/") || slashRel == "skip-single.tmp"
	})
	if err != nil {
		t.Fatalf("ArchiveDir: %v", err)
	}

	// Extract into dstDir with trailing separator.
	dst := t.TempDir()
	if err := ExtractTarGz(dst+string(filepath.Separator), bytes.NewReader(archive.Bytes()), DefaultMaxUncompressedBytes); err != nil {
		t.Fatalf("ExtractTarGz(trailing slash): %v", err)
	}

	gotCfg, err := os.ReadFile(filepath.Join(dst, "config.yml"))
	if err != nil || string(gotCfg) != "mode: cloud\n" {
		t.Fatalf("config.yml = %q (err=%v), want %q", string(gotCfg), err, "mode: cloud\n")
	}
	gotState, err := os.ReadFile(filepath.Join(dst, "nested", "dir", "state.json"))
	if err != nil || string(gotState) != `{"ok":true}` {
		t.Fatalf("state.json = %q (err=%v)", string(gotState), err)
	}
	for _, excluded := range []string{"cache", "skip-single.tmp", "file-link", "dir-link"} {
		if _, err := os.Lstat(filepath.Join(dst, excluded)); !os.IsNotExist(err) {
			t.Fatalf("expected %q to be excluded from archive, stat err=%v", excluded, err)
		}
	}

	// Verify restrictive permissions even when archive header sets permissive/setuid bits and implicit parent dirs.
	permArchive := buildTarGz(t, []tarEntrySpec{
		{hdr: tar.Header{Name: "explicit-dir", Typeflag: tar.TypeDir, Mode: 0o777}},
		{hdr: tar.Header{Name: "implicit/sub/file.txt", Typeflag: tar.TypeReg, Mode: 0o777 | 0o4000}, body: []byte("hello")},
	})
	permDst := t.TempDir()
	if err := ExtractTarGz(permDst, bytes.NewReader(permArchive), DefaultMaxUncompressedBytes); err != nil {
		t.Fatalf("ExtractTarGz(perms): %v", err)
	}
	fi, err := os.Stat(filepath.Join(permDst, "explicit-dir"))
	if err != nil {
		t.Fatalf("stat explicit-dir: %v", err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("explicit-dir perm = %o, want 0700", fi.Mode().Perm())
	}
	fi, err = os.Stat(filepath.Join(permDst, "implicit", "sub"))
	if err != nil {
		t.Fatalf("stat implicit/sub: %v", err)
	}
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("implicit/sub perm = %o, want 0700", fi.Mode().Perm())
	}
	fi, err = os.Stat(filepath.Join(permDst, "implicit", "sub", "file.txt"))
	if err != nil {
		t.Fatalf("stat file.txt: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("file.txt perm = %o, want 0600", fi.Mode().Perm())
	}

	// Verify ArchiveDir with skip == nil and ExtractTarGz with relative dstDir.
	var noSkipBuf bytes.Buffer
	if err := ArchiveDir(permDst, &noSkipBuf, nil); err != nil {
		t.Fatalf("ArchiveDir(skip=nil): %v", err)
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	relRoot := t.TempDir()
	if err := os.Chdir(relRoot); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	if err := ExtractTarGz(".", bytes.NewReader(noSkipBuf.Bytes()), DefaultMaxUncompressedBytes); err != nil {
		t.Fatalf("ExtractTarGz(relative '.'): %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(relRoot, "implicit", "sub", "file.txt")); err != nil || string(got) != "hello" {
		t.Fatalf("relative extract content = %q (err=%v), want hello", string(got), err)
	}
}

func TestWriteEmptyTarGz(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteEmptyTarGz(&buf); err != nil {
		t.Fatalf("WriteEmptyTarGz: %v", err)
	}
	entries := 0
	if err := WalkTarGz(bytes.NewReader(buf.Bytes()), 1024, func(_ string, _ *tar.Header, _ io.Reader) error {
		entries++
		return nil
	}); err != nil {
		t.Fatalf("WalkTarGz(empty): %v", err)
	}
	if entries != 0 {
		t.Fatalf("entries = %d, want 0", entries)
	}
	buffered, err := ValidateAndBufferTarGz(bytes.NewReader(buf.Bytes()), 1024)
	if err != nil {
		t.Fatalf("ValidateAndBufferTarGz(empty): %v", err)
	}
	if !bytes.Equal(buffered, buf.Bytes()) {
		t.Fatalf("buffered bytes mismatch")
	}
	if err := ExtractTarGz(t.TempDir(), bytes.NewReader(buf.Bytes()), 1024); err != nil {
		t.Fatalf("ExtractTarGz(empty): %v", err)
	}
}

func TestArchiveRejectsUnsupportedEntryTypes(t *testing.T) {
	cases := []struct {
		name string
		hdr  tar.Header
	}{
		{
			name: "symlink",
			hdr:  tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		},
		{
			name: "hardlink",
			hdr:  tar.Header{Name: "hard", Typeflag: tar.TypeLink, Linkname: "other.txt"},
		},
		{
			name: "char_device",
			hdr:  tar.Header{Name: "devchar", Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3},
		},
		{
			name: "block_device",
			hdr:  tar.Header{Name: "devblk", Typeflag: tar.TypeBlock, Devmajor: 8, Devminor: 0},
		},
		{
			name: "fifo",
			hdr:  tar.Header{Name: "pipe", Typeflag: tar.TypeFifo},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := buildTarGz(t, []tarEntrySpec{{hdr: tc.hdr}})
			if err := ExtractTarGz(t.TempDir(), bytes.NewReader(data), 1<<20); !errors.Is(err, ErrInvalidArchive) {
				t.Fatalf("ExtractTarGz(%s) err = %v, want ErrInvalidArchive", tc.name, err)
			}
			if _, err := ValidateAndBufferTarGz(bytes.NewReader(data), 1<<20); !errors.Is(err, ErrInvalidArchive) {
				t.Fatalf("ValidateAndBufferTarGz(%s) err = %v, want ErrInvalidArchive", tc.name, err)
			}
		})
	}

	t.Run("legacy TypeRegA accepted as regular file", func(t *testing.T) {
		var raw bytes.Buffer
		payload := []byte("legacy-ok")
		hdrBlk := buildRawTarBlock("legacy.txt", tar.TypeRegA, int64(len(payload)))
		raw.Write(hdrBlk[:])
		raw.Write(payload)
		raw.Write(make([]byte, 512-len(payload)))
		raw.Write(make([]byte, 1024)) // tar EOF marker
		gzData := gzipBytes(t, raw.Bytes())

		dst := t.TempDir()
		if err := ExtractTarGz(dst, bytes.NewReader(gzData), 1<<20); err != nil {
			t.Fatalf("ExtractTarGz(TypeRegA): %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dst, "legacy.txt"))
		if err != nil || string(got) != "legacy-ok" {
			t.Fatalf("legacy.txt = %q (err=%v), want legacy-ok", string(got), err)
		}
	})
}

func TestArchivePathCleaningAndTraversalRejection(t *testing.T) {
	rejected := []struct {
		name     string
		typeflag byte
		path     string
	}{
		{"parent_escape", tar.TypeReg, "../escape.txt"},
		{"dot_parent_escape", tar.TypeReg, "./../escape.txt"},
		{"nested_escape", tar.TypeReg, "a/../../escape.txt"},
		{"bare_dotdot", tar.TypeDir, ".."},
		{"abs_path", tar.TypeReg, "/etc/passwd"},
		{"dot_slash_abs", tar.TypeReg, ".//etc/passwd"},
		{"triple_slash_abs", tar.TypeReg, "///etc/passwd"},
		{"nul_byte", tar.TypeReg, "bad\x00name"},
		{"disguised_reg_dot", tar.TypeReg, "."},
		{"disguised_reg_dot_slash", tar.TypeReg, "./"},
	}

	for _, tc := range rejected {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			var raw bytes.Buffer
			var body []byte
			if tc.typeflag == tar.TypeReg {
				body = []byte("evil")
			}
			// Use a PAX path header when testing NUL bytes because ustar name fields are NUL-terminated.
			if strings.ContainsRune(tc.path, '\x00') {
				paxRec := []byte(formatPAXRecord("path", tc.path))
				paxHdr := buildRawTarBlock("PaxHeaders.0/nul", tar.TypeXHeader, int64(len(paxRec)))
				raw.Write(paxHdr[:])
				raw.Write(paxRec)
				if rem := len(paxRec) % 512; rem != 0 {
					raw.Write(make([]byte, 512-rem))
				}
				blk := buildRawTarBlock("placeholder", tc.typeflag, int64(len(body)))
				raw.Write(blk[:])
			} else {
				blk := buildRawTarBlock(tc.path, tc.typeflag, int64(len(body)))
				raw.Write(blk[:])
			}
			if len(body) > 0 {
				raw.Write(body)
				raw.Write(make([]byte, 512-len(body)))
			}
			raw.Write(make([]byte, 1024))
			gzData := gzipBytes(t, raw.Bytes())

			parent := t.TempDir()
			dst := filepath.Join(parent, "target")
			if err := os.MkdirAll(dst, 0o700); err != nil {
				t.Fatalf("mkdir dst: %v", err)
			}
			if err := ExtractTarGz(dst, bytes.NewReader(gzData), 1<<20); !errors.Is(err, ErrInvalidArchive) {
				t.Fatalf("ExtractTarGz(%q) err = %v, want ErrInvalidArchive", tc.path, err)
			}
			if _, err := ValidateAndBufferTarGz(bytes.NewReader(gzData), 1<<20); !errors.Is(err, ErrInvalidArchive) {
				t.Fatalf("ValidateAndBufferTarGz(%q) err = %v, want ErrInvalidArchive", tc.path, err)
			}
			// Confirm nothing escaped into parent.
			entries, err := os.ReadDir(parent)
			if err != nil {
				t.Fatalf("ReadDir(parent): %v", err)
			}
			if len(entries) != 1 || entries[0].Name() != "target" {
				t.Fatalf("unexpected files created in parent directory: %v", entries)
			}
		})
	}

	t.Run("accept_clean_and_dotdot_prefix_names", func(t *testing.T) {
		data := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: ".", Typeflag: tar.TypeDir}},
			{hdr: tar.Header{Name: "./", Typeflag: tar.TypeDir}},
			{hdr: tar.Header{Name: "./nested/file.txt", Typeflag: tar.TypeReg}, body: []byte("a")},
			{hdr: tar.Header{Name: "..hidden", Typeflag: tar.TypeReg}, body: []byte("b")},
			{hdr: tar.Header{Name: "dir/..dotfile", Typeflag: tar.TypeReg}, body: []byte("c")},
		})
		dst := t.TempDir()
		if err := ExtractTarGz(dst, bytes.NewReader(data), 1<<20); err != nil {
			t.Fatalf("ExtractTarGz(valid names): %v", err)
		}
		for rel, want := range map[string]string{
			"nested/file.txt": "a",
			"..hidden":        "b",
			"dir/..dotfile":   "c",
		} {
			got, err := os.ReadFile(filepath.Join(dst, rel))
			if err != nil || string(got) != want {
				t.Fatalf("%s = %q (err=%v), want %q", rel, string(got), err, want)
			}
		}
	})
}

func TestArchiveEntryCap(t *testing.T) {
	buildDotDirArchive := func(count int) []byte {
		var buf bytes.Buffer
		gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if err != nil {
			t.Fatalf("NewWriterLevel: %v", err)
		}
		tw := tar.NewWriter(gz)
		hdr := &tar.Header{Name: ".", Typeflag: tar.TypeDir, Mode: 0o700}
		for i := 0; i < count; i++ {
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatalf("WriteHeader #%d: %v", i, err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatalf("tw.Close: %v", err)
		}
		if err := gz.Close(); err != nil {
			t.Fatalf("gz.Close: %v", err)
		}
		return buf.Bytes()
	}

	atLimit := buildDotDirArchive(MaxImportEntries)
	if err := WalkTarGz(bytes.NewReader(atLimit), DefaultMaxUncompressedBytes, nil); err != nil {
		t.Fatalf("WalkTarGz(MaxImportEntries=%d) unexpected err: %v", MaxImportEntries, err)
	}
	if _, err := ValidateAndBufferTarGz(bytes.NewReader(atLimit), DefaultMaxUncompressedBytes); err != nil {
		t.Fatalf("ValidateAndBufferTarGz(MaxImportEntries) unexpected err: %v", err)
	}
	if err := ExtractTarGz(t.TempDir(), bytes.NewReader(atLimit), DefaultMaxUncompressedBytes); err != nil {
		t.Fatalf("ExtractTarGz(MaxImportEntries) unexpected err: %v", err)
	}

	overLimit := buildDotDirArchive(MaxImportEntries + 1)
	if err := WalkTarGz(bytes.NewReader(overLimit), DefaultMaxUncompressedBytes, nil); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("WalkTarGz(MaxImportEntries+1) err = %v, want ErrInvalidArchive", err)
	}
	if _, err := ValidateAndBufferTarGz(bytes.NewReader(overLimit), DefaultMaxUncompressedBytes); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("ValidateAndBufferTarGz(MaxImportEntries+1) err = %v, want ErrInvalidArchive", err)
	}
	if err := ExtractTarGz(t.TempDir(), bytes.NewReader(overLimit), DefaultMaxUncompressedBytes); !errors.Is(err, ErrInvalidArchive) {
		t.Fatalf("ExtractTarGz(MaxImportEntries+1) err = %v, want ErrInvalidArchive", err)
	}
}

func TestArchiveSizeLimitsAndZipBomb(t *testing.T) {
	t.Run("exact boundary plus zero byte file allowed", func(t *testing.T) {
		data := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "exact.bin", Typeflag: tar.TypeReg}, body: bytes.Repeat([]byte("A"), 1024)},
			{hdr: tar.Header{Name: "empty.bin", Typeflag: tar.TypeReg}, body: nil},
		})
		if err := ExtractTarGz(t.TempDir(), bytes.NewReader(data), 1024); err != nil {
			t.Fatalf("ExtractTarGz(exact 1024): %v", err)
		}
		if _, err := ValidateAndBufferTarGz(bytes.NewReader(data), 1024); err != nil {
			t.Fatalf("ValidateAndBufferTarGz(exact 1024): %v", err)
		}
	})

	t.Run("single file exceeds limit", func(t *testing.T) {
		data := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "over.bin", Typeflag: tar.TypeReg}, body: bytes.Repeat([]byte("A"), 1025)},
		})
		if err := ExtractTarGz(t.TempDir(), bytes.NewReader(data), 1024); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("err = %v, want ErrInvalidArchive", err)
		}
	})

	t.Run("cumulative files exceed limit", func(t *testing.T) {
		data := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "a.bin", Typeflag: tar.TypeReg}, body: bytes.Repeat([]byte("A"), 600)},
			{hdr: tar.Header{Name: "b.bin", Typeflag: tar.TypeReg}, body: bytes.Repeat([]byte("B"), 600)},
		})
		if err := ExtractTarGz(t.TempDir(), bytes.NewReader(data), 1024); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("ExtractTarGz err = %v, want ErrInvalidArchive", err)
		}
		if _, err := ValidateAndBufferTarGz(bytes.NewReader(data), 1024); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("ValidateAndBufferTarGz err = %v, want ErrInvalidArchive", err)
		}
	})

	t.Run("zip bomb small compressed large uncompressed rejected", func(t *testing.T) {
		data := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "zeros.bin", Typeflag: tar.TypeReg}, body: make([]byte, 64*1024)},
		})
		if len(data) >= 4096 {
			t.Fatalf("expected compressed zeros archive < 4096 bytes, got %d", len(data))
		}
		if err := ExtractTarGz(t.TempDir(), bytes.NewReader(data), 4096); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("ExtractTarGz(zip bomb) err = %v, want ErrInvalidArchive", err)
		}
		if _, err := ValidateAndBufferTarGz(bytes.NewReader(data), 4096); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("ValidateAndBufferTarGz(zip bomb) err = %v, want ErrInvalidArchive", err)
		}
	})

	t.Run("compressed stream exceeds buffer cap", func(t *testing.T) {
		incompressible := make([]byte, 2048)
		if _, err := rand.Read(incompressible); err != nil {
			t.Fatalf("rand.Read: %v", err)
		}
		if _, err := ValidateAndBufferTarGz(bytes.NewReader(incompressible), 1024); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("ValidateAndBufferTarGz(oversized raw) err = %v, want ErrInvalidArchive", err)
		}
	})

	t.Run("non-positive maxUncompressedBytes uses default", func(t *testing.T) {
		data := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "ok.txt", Typeflag: tar.TypeReg}, body: []byte("ok")},
		})
		for _, limit := range []int64{0, -1} {
			if err := ExtractTarGz(t.TempDir(), bytes.NewReader(data), limit); err != nil {
				t.Fatalf("ExtractTarGz(limit=%d): %v", limit, err)
			}
			if _, err := ValidateAndBufferTarGz(bytes.NewReader(data), limit); err != nil {
				t.Fatalf("ValidateAndBufferTarGz(limit=%d): %v", limit, err)
			}
		}
	})

	t.Run("boundedEntryReader enforces limit and maxInt64 safety", func(t *testing.T) {
		er := &boundedEntryReader{
			r:         bytes.NewReader([]byte("0123456789")),
			remaining: 5,
		}
		var out bytes.Buffer
		_, err := io.Copy(&out, er)
		if !errors.Is(err, ErrInvalidArchive) || !er.exceeded {
			t.Fatalf("boundedEntryReader err=%v exceeded=%v, want ErrInvalidArchive & exceeded=true", err, er.exceeded)
		}

		erMax := &boundedEntryReader{
			r:         bytes.NewReader([]byte("ok")),
			remaining: math.MaxInt64,
		}
		got, err := io.ReadAll(erMax)
		if err != nil || string(got) != "ok" {
			t.Fatalf("boundedEntryReader(MaxInt64) = %q (err=%v), want ok", string(got), err)
		}
	})
}

func TestArchiveNegativeAndOverflowHeaderSize(t *testing.T) {
	buildPAXTarEntry := func(name, paxSize string) []byte {
		var raw bytes.Buffer
		paxRec := []byte(formatPAXRecord("size", paxSize))
		paxHdr := buildRawTarBlock("PaxHeaders.0/"+name, tar.TypeXHeader, int64(len(paxRec)))
		raw.Write(paxHdr[:])
		raw.Write(paxRec)
		if rem := len(paxRec) % 512; rem != 0 {
			raw.Write(make([]byte, 512-rem))
		}
		fileHdr := buildRawTarBlock(name, tar.TypeReg, 0)
		raw.Write(fileHdr[:])
		return raw.Bytes()
	}

	t.Run("negative PAX size rejected", func(t *testing.T) {
		var raw bytes.Buffer
		raw.Write(buildPAXTarEntry("neg.bin", "-1"))
		raw.Write(make([]byte, 1024))
		gzData := gzipBytes(t, raw.Bytes())

		if err := ExtractTarGz(t.TempDir(), bytes.NewReader(gzData), 1024); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("ExtractTarGz(size=-1) err = %v, want ErrInvalidArchive", err)
		}
		if _, err := ValidateAndBufferTarGz(bytes.NewReader(gzData), 1024); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("ValidateAndBufferTarGz(size=-1) err = %v, want ErrInvalidArchive", err)
		}
	})

	t.Run("int64 overflow PAX size rejected", func(t *testing.T) {
		var raw bytes.Buffer
		// First write a legitimate 1-byte file so totalBytes becomes 1.
		firstHdr := buildRawTarBlock("one.bin", tar.TypeReg, 1)
		raw.Write(firstHdr[:])
		raw.WriteByte('x')
		raw.Write(make([]byte, 511))
		// Follow with PAX size=MaxInt64 so totalBytes+hdr.Size would wrap negative if added naively.
		raw.Write(buildPAXTarEntry("huge.bin", "9223372036854775807"))
		raw.Write(make([]byte, 1024))
		gzData := gzipBytes(t, raw.Bytes())

		if err := ExtractTarGz(t.TempDir(), bytes.NewReader(gzData), 1024); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("ExtractTarGz(MaxInt64) err = %v, want ErrInvalidArchive", err)
		}
		if _, err := ValidateAndBufferTarGz(bytes.NewReader(gzData), 1024); !errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("ValidateAndBufferTarGz(MaxInt64) err = %v, want ErrInvalidArchive", err)
		}
	})
}

func TestArchiveCorruptStreamsAndMaxBytesError(t *testing.T) {
	t.Run("corrupt streams return ErrInvalidArchive", func(t *testing.T) {
		validGzBadTar := gzipBytes(t, bytes.Repeat([]byte("not-a-tar-header"), 64))
		goodTarGz := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "data.bin", Typeflag: tar.TypeReg}, body: bytes.Repeat([]byte("abcdef"), 200)},
		})
		truncated := goodTarGz[:len(goodTarGz)/2]

		cases := map[string][]byte{
			"empty":         nil,
			"garbage":       []byte("definitely not gzip"),
			"bad_tar":       validGzBadTar,
			"truncated_tar": truncated,
		}
		for name, raw := range cases {
			if err := ExtractTarGz(t.TempDir(), bytes.NewReader(raw), 1<<20); !errors.Is(err, ErrInvalidArchive) {
				t.Fatalf("ExtractTarGz(%s) err = %v, want ErrInvalidArchive", name, err)
			}
			if _, err := ValidateAndBufferTarGz(bytes.NewReader(raw), 1<<20); !errors.Is(err, ErrInvalidArchive) {
				t.Fatalf("ValidateAndBufferTarGz(%s) err = %v, want ErrInvalidArchive", name, err)
			}
		}
	})

	t.Run("MaxBytesError preserved alongside ErrInvalidArchive", func(t *testing.T) {
		// Create incompressible payload > 16 KiB so gzip output is > 16 KiB and trips mid-stream.
		payload := make([]byte, 24*1024)
		if _, err := rand.Read(payload); err != nil {
			t.Fatalf("rand.Read: %v", err)
		}
		archive := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "blob.bin", Typeflag: tar.TypeReg}, body: payload},
		})

		checkBoth := func(label string, err error) {
			t.Helper()
			var maxBytesErr *http.MaxBytesError
			if !errors.As(err, &maxBytesErr) {
				t.Fatalf("%s: expected *http.MaxBytesError via errors.As, got %v", label, err)
			}
			if !errors.Is(err, ErrInvalidArchive) {
				t.Fatalf("%s: expected ErrInvalidArchive via errors.Is, got %v", label, err)
			}
		}

		// 1. ValidateAndBufferTarGz hitting MaxBytesReader.
		rec1 := httptest.NewRecorder()
		limited1 := http.MaxBytesReader(rec1, io.NopCloser(bytes.NewReader(archive)), 64)
		_, err1 := ValidateAndBufferTarGz(limited1, 1<<20)
		checkBoth("ValidateAndBufferTarGz", err1)

		// 2. ExtractTarGz hitting MaxBytesReader during gzip header (tiny limit = 4).
		rec2 := httptest.NewRecorder()
		limited2 := http.MaxBytesReader(rec2, io.NopCloser(bytes.NewReader(archive)), 4)
		err2 := ExtractTarGz(t.TempDir(), limited2, 1<<20)
		checkBoth("ExtractTarGz(header)", err2)

		// 3. ExtractTarGz hitting MaxBytesReader mid-file body (limit = 8192).
		rec3 := httptest.NewRecorder()
		limited3 := http.MaxBytesReader(rec3, io.NopCloser(bytes.NewReader(archive)), 8192)
		err3 := ExtractTarGz(t.TempDir(), limited3, 1<<20)
		checkBoth("ExtractTarGz(body)", err3)
	})

	t.Run("local filesystem error stays unwrapped for HTTP 500 classification", func(t *testing.T) {
		dst := t.TempDir()
		if err := os.WriteFile(filepath.Join(dst, "blocker"), []byte("file"), 0o600); err != nil {
			t.Fatalf("write blocker: %v", err)
		}
		archive := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "blocker/child.txt", Typeflag: tar.TypeReg}, body: []byte("hi")},
		})
		err := ExtractTarGz(dst, bytes.NewReader(archive), 1<<20)
		if err == nil {
			t.Fatal("expected filesystem error when parent path is a regular file")
		}
		if errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("expected local FS error NOT to wrap ErrInvalidArchive, got %v", err)
		}
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			t.Fatalf("expected local FS error NOT to match *http.MaxBytesError, got %v", err)
		}
	})
}

func TestExtractTarGzRefusesDestinationSymlinks(t *testing.T) {
	assertNonInvalidArchiveErr := func(t *testing.T, label string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected non-nil error, got nil", label)
		}
		if errors.Is(err, ErrInvalidArchive) {
			t.Fatalf("%s: expected plain local-FS error (NOT ErrInvalidArchive), got %v", label, err)
		}
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			t.Fatalf("%s: expected non-MaxBytesError, got %v", label, err)
		}
	}

	t.Run("pre-existing file symlink inside dstDir", func(t *testing.T) {
		outside := t.TempDir()
		victim := filepath.Join(outside, "victim.txt")
		if err := os.WriteFile(victim, []byte("ORIGINAL"), 0o600); err != nil {
			t.Fatalf("write victim: %v", err)
		}
		dst := t.TempDir()
		if err := os.Symlink(victim, filepath.Join(dst, "evil.txt")); err != nil {
			t.Fatalf("symlink evil.txt: %v", err)
		}

		archive := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "evil.txt", Typeflag: tar.TypeReg}, body: []byte("PWNED")},
		})
		err := ExtractTarGz(dst, bytes.NewReader(archive), 1<<20)
		assertNonInvalidArchiveErr(t, "file symlink", err)

		got, readErr := os.ReadFile(victim)
		if readErr != nil {
			t.Fatalf("read victim: %v", readErr)
		}
		if string(got) != "ORIGINAL" {
			t.Fatalf("outside victim was overwritten: got %q, want ORIGINAL", string(got))
		}
	})

	t.Run("pre-existing dangling file symlink inside dstDir", func(t *testing.T) {
		outside := t.TempDir()
		targetOutside := filepath.Join(outside, "created.txt")
		dst := t.TempDir()
		if err := os.Symlink(targetOutside, filepath.Join(dst, "dangling.txt")); err != nil {
			t.Fatalf("symlink dangling.txt: %v", err)
		}

		archive := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "dangling.txt", Typeflag: tar.TypeReg}, body: []byte("PWNED")},
		})
		err := ExtractTarGz(dst, bytes.NewReader(archive), 1<<20)
		assertNonInvalidArchiveErr(t, "dangling file symlink", err)

		if _, statErr := os.Lstat(targetOutside); !os.IsNotExist(statErr) {
			t.Fatalf("outside target should not exist, stat err=%v", statErr)
		}
	})

	t.Run("pre-existing directory symlink inside dstDir for file and dir entries", func(t *testing.T) {
		outside := t.TempDir()
		dst := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(dst, "sub")); err != nil {
			t.Fatalf("symlink sub: %v", err)
		}

		fileArchive := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "sub/pwned.txt", Typeflag: tar.TypeReg}, body: []byte("PWNED")},
		})
		err := ExtractTarGz(dst, bytes.NewReader(fileArchive), 1<<20)
		assertNonInvalidArchiveErr(t, "dir symlink (file entry)", err)
		if _, statErr := os.Lstat(filepath.Join(outside, "pwned.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("outside/pwned.txt should not exist, stat err=%v", statErr)
		}

		dirArchive := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "sub/nested", Typeflag: tar.TypeDir}},
		})
		err = ExtractTarGz(dst, bytes.NewReader(dirArchive), 1<<20)
		assertNonInvalidArchiveErr(t, "dir symlink (dir entry)", err)
		if _, statErr := os.Lstat(filepath.Join(outside, "nested")); !os.IsNotExist(statErr) {
			t.Fatalf("outside/nested should not exist, stat err=%v", statErr)
		}
	})

	t.Run("pre-existing nested directory symlink inside dstDir", func(t *testing.T) {
		outside := t.TempDir()
		dst := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dst, "a"), 0o700); err != nil {
			t.Fatalf("mkdir a: %v", err)
		}
		if err := os.Symlink(outside, filepath.Join(dst, "a", "b")); err != nil {
			t.Fatalf("symlink a/b: %v", err)
		}

		archive := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "a/b/pwned.txt", Typeflag: tar.TypeReg}, body: []byte("PWNED")},
		})
		err := ExtractTarGz(dst, bytes.NewReader(archive), 1<<20)
		assertNonInvalidArchiveErr(t, "nested dir symlink", err)
		if _, statErr := os.Lstat(filepath.Join(outside, "pwned.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("outside/pwned.txt should not exist, stat err=%v", statErr)
		}
	})

	t.Run("dstDir itself is a symlink", func(t *testing.T) {
		outside := t.TempDir()
		dstLink := filepath.Join(t.TempDir(), "dst-link")
		if err := os.Symlink(outside, dstLink); err != nil {
			t.Fatalf("symlink dstLink: %v", err)
		}

		archive := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "pwned.txt", Typeflag: tar.TypeReg}, body: []byte("PWNED")},
		})
		err := ExtractTarGz(dstLink, bytes.NewReader(archive), 1<<20)
		assertNonInvalidArchiveErr(t, "symlink dstDir", err)
		if _, statErr := os.Lstat(filepath.Join(outside, "pwned.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("outside/pwned.txt should not exist, stat err=%v", statErr)
		}
	})

	t.Run("symlink in ancestor above dstDir is allowed", func(t *testing.T) {
		base := t.TempDir()
		realParent := filepath.Join(base, "real-parent")
		realDst := filepath.Join(realParent, "dst")
		if err := os.MkdirAll(realDst, 0o700); err != nil {
			t.Fatalf("mkdir realDst: %v", err)
		}
		parentLink := filepath.Join(base, "parent-link")
		if err := os.Symlink(realParent, parentLink); err != nil {
			t.Fatalf("symlink parentLink: %v", err)
		}

		archive := buildTarGz(t, []tarEntrySpec{
			{hdr: tar.Header{Name: "nested/ok.txt", Typeflag: tar.TypeReg}, body: []byte("safe")},
		})
		if err := ExtractTarGz(filepath.Join(parentLink, "dst"), bytes.NewReader(archive), 1<<20); err != nil {
			t.Fatalf("ExtractTarGz through symlinked ancestor failed: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(realDst, "nested", "ok.txt"))
		if err != nil || string(got) != "safe" {
			t.Fatalf("nested/ok.txt = %q (err=%v), want safe", string(got), err)
		}
	})
}

func TestWriteFileNoFollow(t *testing.T) {
	dir := t.TempDir()

	t.Run("fresh file creation with exact permissions", func(t *testing.T) {
		p := filepath.Join(dir, "fresh.txt")
		if err := WriteFileNoFollow(p, []byte("hello"), 0o600); err != nil {
			t.Fatalf("WriteFileNoFollow: %v", err)
		}
		got, err := os.ReadFile(p)
		if err != nil || string(got) != "hello" {
			t.Fatalf("content = %q (err=%v), want hello", string(got), err)
		}
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatalf("Lstat(%s): %v", p, err)
		}
		if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v, want regular 0600", fi.Mode())
		}
	})

	t.Run("replaces existing regular file cleanly", func(t *testing.T) {
		p := filepath.Join(dir, "existing.txt")
		if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
			t.Fatalf("write old: %v", err)
		}
		if err := WriteFileNoFollow(p, []byte("new-value"), 0o600); err != nil {
			t.Fatalf("WriteFileNoFollow: %v", err)
		}
		got, err := os.ReadFile(p)
		if err != nil || string(got) != "new-value" {
			t.Fatalf("content = %q (err=%v), want new-value", string(got), err)
		}
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatalf("Lstat(%s): %v", p, err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("perm = %o, want 0600", fi.Mode().Perm())
		}
	})

	t.Run("never follows pre-existing symlink", func(t *testing.T) {
		victim := filepath.Join(dir, "victim.txt")
		if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
			t.Fatalf("write victim: %v", err)
		}
		link := filepath.Join(dir, "secret-link")
		if err := os.Symlink(victim, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if err := WriteFileNoFollow(link, []byte("replacement"), 0o600); err != nil {
			t.Fatalf("WriteFileNoFollow: %v", err)
		}
		gotVictim, _ := os.ReadFile(victim)
		if string(gotVictim) != "untouched" {
			t.Fatalf("victim overwritten: %q", string(gotVictim))
		}
		fi, err := os.Lstat(link)
		if err != nil {
			t.Fatalf("Lstat(%s): %v", link, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || fi.Mode().Perm() != 0o600 {
			t.Fatalf("expected symlink replaced by regular 0600 file, got mode=%v", fi.Mode())
		}
		gotLink, _ := os.ReadFile(link)
		if string(gotLink) != "replacement" {
			t.Fatalf("link content = %q, want replacement", string(gotLink))
		}
	})

	t.Run("non-existent parent directory returns error", func(t *testing.T) {
		p := filepath.Join(dir, "no-such-dir", "file.txt")
		if err := WriteFileNoFollow(p, []byte("x"), 0o600); err == nil {
			t.Fatal("expected error for non-existent parent directory")
		}
	})
}

func TestBuildNoProxyValue(t *testing.T) {
	tests := []struct {
		name     string
		proxyURL string
		extras   []string
		want     string
	}{
		{
			name:     "defaults only",
			proxyURL: "",
			want:     "localhost,127.0.0.1,host.containers.internal",
		},
		{
			name:     "custom llm proxy host",
			proxyURL: "http://host.docker.internal:18091/internal/llm",
			want:     "localhost,127.0.0.1,host.containers.internal,host.docker.internal",
		},
		{
			name:     "extra domain and ip llm proxy preserve exact order",
			proxyURL: "http://192.168.110.20:18091/internal/llm",
			extras:   []string{".cube.app"},
			want:     "localhost,127.0.0.1,host.containers.internal,.cube.app,192.168.110.20",
		},
		{
			name:     "case-insensitive deduplication across defaults extras and url",
			proxyURL: "http://HOST.CONTAINERS.INTERNAL:18091/internal/llm",
			extras:   []string{"LOCALHOST", " .cube.app ", ".CUBE.APP", "127.0.0.1"},
			want:     "localhost,127.0.0.1,host.containers.internal,.cube.app",
		},
		{
			name:     "empty whitespace extras and malformed url ignored",
			proxyURL: "://bad-url",
			extras:   []string{"", "   ", "\t"},
			want:     "localhost,127.0.0.1,host.containers.internal",
		},
		{
			name:     "ipv6 llm proxy hostname strips brackets and port",
			proxyURL: "http://[::1]:18091/internal/llm",
			want:     "localhost,127.0.0.1,host.containers.internal,::1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := BuildNoProxyValue(tc.proxyURL, tc.extras...); got != tc.want {
				t.Fatalf("BuildNoProxyValue(%q, %v) = %q, want %q", tc.proxyURL, tc.extras, got, tc.want)
			}
		})
	}
}

func TestArchiveRejectsFileDirPathCollisions(t *testing.T) {
	cases := []struct {
		name    string
		entries []tarEntrySpec
	}{
		{
			name: "file_then_nested_file",
			entries: []tarEntrySpec{
				{hdr: tar.Header{Name: "foo", Typeflag: tar.TypeReg}, body: []byte("file")},
				{hdr: tar.Header{Name: "foo/bar", Typeflag: tar.TypeReg}, body: []byte("child")},
			},
		},
		{
			name: "dir_then_same_name_file",
			entries: []tarEntrySpec{
				{hdr: tar.Header{Name: "bar/", Typeflag: tar.TypeDir}},
				{hdr: tar.Header{Name: "bar", Typeflag: tar.TypeReg}, body: []byte("file")},
			},
		},
		{
			name: "file_then_same_name_dir",
			entries: []tarEntrySpec{
				{hdr: tar.Header{Name: "a/b", Typeflag: tar.TypeReg}, body: []byte("file")},
				{hdr: tar.Header{Name: "a/b/", Typeflag: tar.TypeDir}},
			},
		},
		{
			name: "implicit_parent_dir_then_file",
			entries: []tarEntrySpec{
				{hdr: tar.Header{Name: "a/b/c", Typeflag: tar.TypeReg}, body: []byte("leaf")},
				{hdr: tar.Header{Name: "a/b", Typeflag: tar.TypeReg}, body: []byte("collision")},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := buildTarGz(t, tc.entries)
			dst := t.TempDir()
			err := ExtractTarGz(dst, bytes.NewReader(data), 1<<20)
			if !errors.Is(err, ErrInvalidArchive) {
				t.Fatalf("ExtractTarGz(%s) err = %v, want ErrInvalidArchive", tc.name, err)
			}
			if strings.Contains(err.Error(), dst) {
				t.Fatalf("ExtractTarGz(%s) leaked host path %q in error %q", tc.name, dst, err.Error())
			}
			if _, err := ValidateAndBufferTarGz(bytes.NewReader(data), 1<<20); !errors.Is(err, ErrInvalidArchive) {
				t.Fatalf("ValidateAndBufferTarGz(%s) err = %v, want ErrInvalidArchive", tc.name, err)
			}
		})
	}
}

func TestArchiveDirUnreadableFirstRegularFileWritesZeroBytes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read 0000 regular files")
	}
	srcDir := t.TempDir()
	unreadable := filepath.Join(srcDir, "a-secret.txt")
	if err := os.WriteFile(unreadable, []byte("secret"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Chmod(unreadable, 0o000); err != nil {
		t.Fatalf("Chmod 0000: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(unreadable, 0o600)
	})

	var buf bytes.Buffer
	err := ArchiveDir(srcDir, &buf, nil)
	if err == nil {
		t.Fatal("expected ArchiveDir to fail on unreadable regular file")
	}
	if buf.Len() != 0 {
		t.Fatalf("expected 0 bytes written when first regular file cannot be opened, got %d bytes", buf.Len())
	}
}
