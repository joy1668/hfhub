// Package syncer 执行同步任务：本地目录 → HF 仓库。
// 支持 zip / tar.gz 压缩整目录后上传，或逐文件镜像同步。
package syncer

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"hfhub/internal/hf"
	"hfhub/internal/store"
)

// Result 一次同步的执行结果
type Result struct {
	Files    int      `json:"files"`
	Uploaded int      `json:"uploaded"` // 本地→HF 成功数
	Skipped  int      `json:"skipped"`
	Excluded int      `json:"excluded,omitempty"` // 命中排除规则而被跳过的文件数
	Errors   []string `json:"errors,omitempty"`
	Archives []string `json:"archives,omitempty"`
	Up       int      `json:"up,omitempty"` // 上行传输数（不含跳过）
	Down     int      `json:"down,omitempty"`
}

// Runner 持有 store 引用，负责执行 job
type Runner struct {
	St *store.Store
}

// RunJob 执行同步任务（调用方已 TryLockJob）
func (r *Runner) RunJob(job *store.SyncJob) *Result {
	res := &Result{}
	st := r.St.GetStorage(job.StorageID)
	if st == nil {
		res.Errors = append(res.Errors, "storage 不存在: "+job.StorageID)
		return res
	}
	token, _ := r.St.TokenValue(st.TokenID)
	client := hf.New(st.Endpoint, st.RepoType, st.RepoID, st.Revision, token)

	remoteDir := strings.Trim(job.RemoteDir, "/")
	dir := job.Direction // "" 兼容旧任务 = up

	// 压缩模式仅对上行有意义；down/both 下的压缩任务按 up 处理压缩、再跑镜像下行
	if dir == "down" && (job.Compress == "zip" || job.Compress == "targz") {
		res.Errors = append(res.Errors, "HF→本地 方向不支持压缩模式，请选「逐文件镜像」")
		return res
	}

	if dir == "up" || dir == "both" {
		r.runUp(job, client, remoteDir, res)
		if dir == "both" && len(res.Errors) > 0 {
			return res // 上行有错就不做下行，避免状态混乱
		}
	}
	if dir == "down" || dir == "both" {
		r.runDown(job, client, remoteDir, res)
	}
	return res
}

// runUp 本地 → HF。压缩模式打单个压缩包；否则逐文件镜像（按 size 跳过）。
func (r *Runner) runUp(job *store.SyncJob, client *hf.Client, remoteDir string, res *Result) {
	ex := syncerExcludes(job)
	// 压缩模式：整个目录打成单个压缩包上传
	if job.Compress == "zip" || job.Compress == "targz" {
		ext, data, excluded, err := compressDir(job.LocalDir, job.Compress, ex)
		if err != nil {
			res.Errors = append(res.Errors, "压缩失败: "+err.Error())
			return
		}
		res.Excluded += excluded
		name := filepath.Base(job.LocalDir) + "_" + time.Now().Format("20060102-150405") + ext
		remote := name
		if remoteDir != "" {
			remote = remoteDir + "/" + name
		}
		if err := client.UploadFile(remote, data); err != nil {
			res.Errors = append(res.Errors, "上传压缩包失败: "+err.Error())
			return
		}
		res.Uploaded = 1
		res.Up = 1
		res.Archives = append(res.Archives, remote)
		return
	}

	// 镜像模式：本地 → 远端逐文件对比（按 size + 远端是否存在）
	entries, err := client.ListRepoFiles(remoteDir)
	if err != nil {
		// 远端目录不存在不算失败——首次同步
		if !strings.Contains(err.Error(), "404") && !strings.Contains(err.Error(), "Entry not found") {
			res.Errors = append(res.Errors, "列远端目录失败: "+err.Error())
			return
		}
	}
	remoteSizes := map[string]int64{}
	for _, e := range entries {
		remoteSizes[e.Path] = e.Size
	}

	var files []string
	relRoot, _ := filepath.Abs(job.LocalDir)
	err = filepath.Walk(job.LocalDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil //nolint
		}
		rel, relErr := filepath.Rel(relRoot, p)
		if relErr != nil {
			return nil //nolint
		}
		relSlash := filepath.ToSlash(rel)
		// 目录命中排除规则时整棵子树跳过，不必逐文件统计。
		if info.IsDir() {
			if relSlash != "." && ex.Match(relSlash) {
				res.Excluded++
				return filepath.SkipDir
			}
			return nil //nolint
		}
		if info.Name() == ".gitkeep" || strings.HasPrefix(info.Name(), ".DS_Store") {
			return nil //nolint
		}
		if ex.Match(relSlash) {
			res.Excluded++
			return nil //nolint
		}
		files = append(files, p)
		return nil //nolint
	})
	if err != nil {
		res.Errors = append(res.Errors, "遍历本地目录失败: "+err.Error())
		return
	}
	res.Files = len(files)

	sem := make(chan struct{}, clamp(job.Concurrency, 1, 8))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, f := range files {
		rel, err := filepath.Rel(relRoot, f)
		if err != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		remote := rel
		if remoteDir != "" {
			remote = remoteDir + "/" + rel
		}
		info, err := os.Stat(f)
		if err != nil {
			continue
		}
		if sz, ok := remoteSizes[remote]; ok && sz == info.Size() {
			mu.Lock()
			res.Skipped++
			mu.Unlock()
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(f, remote string, size int64) {
			defer wg.Done()
			defer func() { <-sem }()
			data, err := os.ReadFile(f)
			if err != nil {
				mu.Lock()
				res.Errors = append(res.Errors, "读 "+f+": "+err.Error())
				mu.Unlock()
				return
			}
			if err := client.UploadFile(remote, data); err != nil {
				mu.Lock()
				res.Errors = append(res.Errors, "传 "+remote+": "+err.Error())
				mu.Unlock()
				return
			}
			mu.Lock()
			res.Uploaded++
			res.Up++
			mu.Unlock()
		}(f, remote, info.Size())
	}
	wg.Wait()
}

// runDown HF → 本地。逐文件对比 size：远端有而本地无（或大小不同）→ 拉到本地。
// 本地多出的文件不动（不是删除式镜像）。
func (r *Runner) runDown(job *store.SyncJob, client *hf.Client, remoteDir string, res *Result) {
	entries, err := client.ListRepoFiles(remoteDir)
	if err != nil {
		if !strings.Contains(err.Error(), "404") && !strings.Contains(err.Error(), "Entry not found") {
			res.Errors = append(res.Errors, "列远端目录失败: "+err.Error())
			return
		}
		return // 远端空目录：无东西可拉
	}
	res.Files = len(entries)

	localSizes := map[string]int64{}
	if err := filepath.Walk(job.LocalDir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil //nolint
		}
		relRoot, _ := filepath.Abs(job.LocalDir)
		rel, err := filepath.Rel(relRoot, p)
		if err != nil {
			return nil //nolint
		}
		localSizes[filepath.ToSlash(rel)] = info.Size()
		return nil //nolint
	}); err != nil && !os.IsNotExist(err) {
		// 本地目录不存在也行——首次下行，MkdirAll 会建
	}

	relRoot, _ := filepath.Abs(job.LocalDir)
	ex := syncerExcludes(job)
	sem := make(chan struct{}, clamp(job.Concurrency, 1, 8))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, e := range entries {
		rel := e.Path
		if remoteDir != "" {
			rel = strings.TrimPrefix(strings.TrimPrefix(e.Path, remoteDir), "/")
		}
		if rel == "" || strings.HasSuffix(e.Path, ".gitkeep") {
			continue
		}
		if ex.Match(rel) {
			res.Excluded++
			continue
		}
		if sz, ok := localSizes[rel]; ok && sz == e.Size {
			mu.Lock()
			res.Skipped++
			mu.Unlock()
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(e hf.TreeEntry, rel string) {
			defer wg.Done()
			defer func() { <-sem }()
			dst := filepath.Join(relRoot, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				mu.Lock()
				res.Errors = append(res.Errors, "建目录 "+dst+": "+err.Error())
				mu.Unlock()
				return
			}
			data, err := client.Download(e.Path)
			if err != nil {
				mu.Lock()
				res.Errors = append(res.Errors, "拉 "+e.Path+": "+err.Error())
				mu.Unlock()
				return
			}
			if err := os.WriteFile(dst, data, 0o644); err != nil {
				mu.Lock()
				res.Errors = append(res.Errors, "写 "+dst+": "+err.Error())
				mu.Unlock()
				return
			}
			// The repo stores no original mtime, only the commit that last
			// touched each path; stamping that beats every file reading "now".
			if e.LastCommit != nil {
				stampDownloadedMtime(dst, e.LastCommit.Date)
			}
			mu.Lock()
			res.Down++
			mu.Unlock()
		}(e, rel)
	}
	wg.Wait()
}

// syncerExcludes 把任务的规则文本行转成匹配器。
func syncerExcludes(job *store.SyncJob) *Excludes {
	return ParseExcludes(job.Excludes)
}

// stampDownloadedMtime 用远端提交时间回填本地文件的修改时间。
// 空的或无法解析的时间被忽略（保持刚写盘的时间），不返回错误——时间戳
// 是锦上添花，不该让一次成功的下载变成失败。
func stampDownloadedMtime(dst, rfc3339 string) {
	if rfc3339 == "" {
		return
	}
	ts, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return
	}
	_ = os.Chtimes(dst, ts, ts)
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// compressDir 把目录压成 zip 或 tar.gz 字节流，跳过被排除的条目。
// 返回压缩包扩展名、字节流与被排除的条目数。
func compressDir(dir, mode string, ex *Excludes) (string, []byte, int, error) {
	ext := ".zip"
	if mode == "targz" {
		ext = ".tar.gz"
	}
	excluded := 0
	// 遍历时统一过滤：目录命中直接 SkipDir，文件命中则跳过。
	walk := func(fn func(p string, info os.FileInfo) error) error {
		return filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, relErr := filepath.Rel(dir, p)
			if relErr != nil {
				return relErr
			}
			relSlash := filepath.ToSlash(rel)
			if info.IsDir() {
				if relSlash != "." && ex.Match(relSlash) {
					excluded++
					return filepath.SkipDir
				}
				return fn(p, info)
			}
			if ex.Match(relSlash) {
				excluded++
				return nil //nolint
			}
			return fn(p, info)
		})
	}
	var raw bytes.Buffer
	if mode == "zip" {
		zw := zip.NewWriter(&raw)
		err := walk(func(p string, info os.FileInfo) error {
			if info.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				return err
			}
			// Create() stamps every entry with a zero time (reads back as 1979);
			// CreateHeader keeps the source mtime so an extracted archive still
			// carries the user's real file times.
			hdr, err := zip.FileInfoHeader(info)
			if err != nil {
				return err
			}
			hdr.Name = filepath.ToSlash(rel)
			hdr.Method = zip.Deflate
			w, err := zw.CreateHeader(hdr)
			if err != nil {
				return err
			}
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(w, f)
			return err
		})
		if err != nil {
			return "", nil, 0, err
		}
		if err := zw.Close(); err != nil {
			return "", nil, 0, err
		}
	} else {
		gw := gzip.NewWriter(&raw)
		tw := tar.NewWriter(gw)
		err := walk(func(p string, info os.FileInfo) error {
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				return err
			}
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			hdr.Name = filepath.ToSlash(rel)
			if info.IsDir() {
				hdr.Name += "/"
				return tw.WriteHeader(hdr)
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(tw, f)
			return err
		})
		if err != nil {
			return "", nil, 0, err
		}
		if err := tw.Close(); err != nil {
			return "", nil, 0, err
		}
		if err := gw.Close(); err != nil {
			return "", nil, 0, err
		}
	}
	return ext, raw.Bytes(), excluded, nil
}
