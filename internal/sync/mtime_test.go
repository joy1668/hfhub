package syncer

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 压缩包必须保留源文件的 mtime：zw.Create 会写成零值（1979），
// 解包后所有文件时间踩平，用户分不清新旧。
func TestCompressDirPreservesModTime(t *testing.T) {
	src := t.TempDir()
	p := filepath.Join(src, "a.txt")
	if err := os.WriteFile(p, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2021, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := os.Chtimes(p, stamp, stamp); err != nil {
		t.Fatal(err)
	}

	_, zdata, _, err := compressDir(src, "zip", ParseExcludes(nil))
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zdata), int64(len(zdata)))
	if err != nil {
		t.Fatal(err)
	}
	if got := zr.File[0].Modified.UTC(); !got.Equal(stamp) {
		t.Fatalf("zip entry mtime = %s, want %s", got, stamp)
	}

	_, tdata, _, err := compressDir(src, "targz", ParseExcludes(nil))
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(tdata))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	// tar 的第一个条目通常是根目录（./），要找到文件本身再断言。
	var fileMod time.Time
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		if h.Typeflag == tar.TypeReg {
			fileMod = h.ModTime.UTC()
			break
		}
	}
	if !fileMod.Equal(stamp) {
		t.Fatalf("tar file entry mtime = %s, want %s", fileMod, stamp)
	}
}

// 下载侧用 lastCommit.date 回填 mtime：远端不存原始 mtime，
// 但至少不该让每份文件都读成「刚刚」。
func TestStampDownloadedMtime(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(dst, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2022, 7, 8, 9, 10, 11, 0, time.UTC)
	stampDownloadedMtime(dst, stamp.Format(time.RFC3339))
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().UTC().Equal(stamp) {
		t.Fatalf("mtime = %s, want %s", fi.ModTime().UTC(), stamp)
	}

	// 空值与非法值都不能改 mtime。
	before := fi.ModTime()
	stampDownloadedMtime(dst, "")
	stampDownloadedMtime(dst, "not-a-time")
	fi2, _ := os.Stat(dst)
	if !fi2.ModTime().Equal(before) {
		t.Fatalf("invalid stamps must not touch mtime")
	}
}
