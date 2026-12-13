package api

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"hfhub/internal/hf"
)

// ---------- 传输进度 ----------

type xfer struct {
	Name     string    `json:"name"`
	Phase    string    `json:"phase"`
	Done     int64     `json:"done"`
	Total    int64     `json:"total"`
	Err      string    `json:"err,omitempty"`
	Finished bool      `json:"finished"`
	Updated  time.Time `json:"-"`
}

type progressStore struct {
	mu sync.Mutex
	m  map[string]*xfer
}

func newProgressStore() *progressStore {
	return &progressStore{m: map[string]*xfer{}}
}

// put 更新（必要时创建）一条进度。前端轮询读取。
func (p *progressStore) put(id string, fn func(*xfer)) {
	if id == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	x := p.m[id]
	if x == nil {
		x = &xfer{}
		p.m[id] = x
	}
	fn(x)
	x.Updated = time.Now()
	// 条目多时顺手清理过期的，避免 map 无界增长
	if len(p.m) > 256 {
		cut := time.Now().Add(-20 * time.Minute)
		for k, v := range p.m {
			if v.Updated.Before(cut) {
				delete(p.m, k)
			}
		}
	}
}

func (p *progressStore) get(id string) (xfer, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	x := p.m[id]
	if x == nil {
		return xfer{}, false
	}
	return *x, true
}

// progReader 每读一段回调一次已读字节数，节流到 ~150ms。
type progReader struct {
	r    io.Reader
	done int64
	cb   func(int64)
	tick time.Time
}

func (p *progReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.done += int64(n)
		now := time.Now()
		if now.Sub(p.tick) > 150*time.Millisecond || err == io.EOF {
			p.tick = now
			if p.cb != nil {
				p.cb(p.done)
			}
		}
	}
	return n, err
}

func (s *Server) handleProgress(w http.ResponseWriter, r *http.Request) {
	x, ok := s.prog.get(r.URL.Query().Get("id"))
	if !ok {
		writeJSON(w, 200, okResp{OK: false, Error: "没有该传输进度"})
		return
	}
	writeJSON(w, 200, okResp{OK: true, Result: x})
}

// ---------- 上传 ----------

// handleFileUpload 接收单个文件：边收边算 sha256 落临时文件，再按
// regular / lfs 分流上传。progress_id 用于前端实时查询服务端侧进度。
func (s *Server) handleFileUpload(w http.ResponseWriter, r *http.Request) {
	st := s.St.GetStorage(r.PathValue("id"))
	if st == nil {
		writeJSON(w, 404, okResp{OK: false, Error: "storage 不存在"})
		return
	}
	const maxUpload = 5 << 30 // 5GB
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, 400, okResp{OK: false, Error: "解析上传失败: " + err.Error()})
		return
	}
	f, hdr, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, 400, okResp{OK: false, Error: "multipart 字段 file 必填: " + err.Error()})
		return
	}
	defer f.Close()

	name := path.Base(strings.ReplaceAll(hdr.Filename, "\\", "/"))
	remote := strings.Trim(r.FormValue("path"), "/")
	if remote == "" {
		remote = "uploads/" + time.Now().Format("20060102-150405") + "/" + name
	}
	pid := r.FormValue("progress_id")
	total := hdr.Size

	s.prog.put(pid, func(x *xfer) {
		x.Name = name
		x.Total = total
		x.Phase = "接收"
	})

	// 落临时文件并同步算哈希（LFS 需要先知道 oid）
	tmp, err := os.CreateTemp("", "hfhub-up-*")
	if err != nil {
		s.failXfer(pid, total, "创建临时文件失败: "+err.Error())
		writeJSON(w, 200, okResp{OK: false, Error: "创建临时文件失败"})
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	defer tmp.Close()

	h := sha256.New()
	pr := &progReader{r: io.TeeReader(f, h), cb: func(n int64) {
		s.prog.put(pid, func(x *xfer) { x.Done = n; x.Phase = "接收" })
	}}
	if _, err := io.Copy(tmp, pr); err != nil {
		s.failXfer(pid, total, "读取上传内容失败: "+err.Error())
		writeJSON(w, 200, okResp{OK: false, Error: "读取上传内容失败: " + err.Error()})
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		s.failXfer(pid, total, "临时文件不可读")
		writeJSON(w, 200, okResp{OK: false, Error: "临时文件不可读"})
		return
	}
	sampleBuf := make([]byte, 128)
	n, _ := io.ReadFull(tmp, sampleBuf)
	sample := string(sampleBuf[:n])
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		s.failXfer(pid, total, "临时文件不可读")
		writeJSON(w, 200, okResp{OK: false, Error: "临时文件不可读"})
		return
	}

	token, _ := s.St.TokenValue(st.TokenID)
	c := hf.New(st.Endpoint, st.RepoType, st.RepoID, st.Revision, token)

	mode, err := c.UploadMode(remote, sample, total)
	if err != nil {
		s.failXfer(pid, total, err.Error())
		writeJSON(w, 200, okResp{OK: false, Error: err.Error()})
		return
	}

	if mode == "lfs" {
		s.prog.put(pid, func(x *xfer) { x.Done = 0; x.Phase = "上传到 HF" })
		oid := hex.EncodeToString(h.Sum(nil))
		up := &progReader{r: tmp, cb: func(n int64) {
			s.prog.put(pid, func(x *xfer) { x.Done = n; x.Phase = "上传到 HF" })
		}}
		err = c.UploadLfsStream(remote, oid, total, up)
	} else {
		s.prog.put(pid, func(x *xfer) { x.Phase = "提交" })
		data, rerr := io.ReadAll(tmp)
		if rerr != nil {
			err = rerr
		} else {
			err = c.UploadRegular(remote, data)
		}
	}
	if err != nil {
		s.failXfer(pid, total, err.Error())
		writeJSON(w, 200, okResp{OK: false, Error: err.Error()})
		return
	}

	s.prog.put(pid, func(x *xfer) {
		x.Done = total
		x.Phase = "完成"
		x.Finished = true
	})
	writeJSON(w, 200, okResp{OK: true, Result: map[string]string{"path": remote}})
}

func (s *Server) failXfer(pid string, total int64, msg string) {
	s.prog.put(pid, func(x *xfer) {
		x.Phase = "失败"
		x.Err = msg
		x.Finished = true
		if x.Total == 0 {
			x.Total = total
		}
	})
}

// ---------- 目录打包下载 ----------

// handleFolderZip 把远端某个目录（含子目录）流式打成 zip 下发，
// 前端用流式读取显示下载进度。
func (s *Server) handleFolderZip(w http.ResponseWriter, r *http.Request) {
	st := s.St.GetStorage(r.PathValue("id"))
	if st == nil {
		writeJSON(w, 404, okResp{OK: false, Error: "storage 不存在"})
		return
	}
	dir := strings.Trim(r.URL.Query().Get("path"), "/")
	token, _ := s.St.TokenValue(st.TokenID)
	c := hf.New(st.Endpoint, st.RepoType, st.RepoID, st.Revision, token)

	entries, err := c.Tree(dir, true)
	if err != nil {
		writeJSON(w, 200, okResp{OK: false, Error: err.Error()})
		return
	}
	var files []hf.TreeEntry
	for _, e := range entries {
		if e.Type == "file" && !strings.HasSuffix(e.Path, ".gitkeep") {
			files = append(files, e)
		}
	}
	if len(files) == 0 {
		writeJSON(w, 200, okResp{OK: false, Error: "目录为空"})
		return
	}

	base := path.Base(dir)
	if dir == "" || base == "." || base == "/" {
		base = st.RepoID
		if i := strings.LastIndex(base, "/"); i >= 0 {
			base = base[i+1:]
		}
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename*=UTF-8''%s.zip`, url.PathEscape(base)))

	zw := zip.NewWriter(w)
	defer zw.Close()
	for _, e := range files {
		rel := e.Path
		if dir != "" {
			rel = strings.TrimPrefix(strings.TrimPrefix(e.Path, dir), "/")
		}
		hdr := &zip.FileHeader{Name: rel, Method: zip.Deflate}
		if e.LastCommit != nil {
			if ts, perr := time.Parse(time.RFC3339, e.LastCommit.Date); perr == nil {
				hdr.SetModTime(ts)
			}
		}
		fw, cerr := zw.CreateHeader(hdr)
		if cerr != nil {
			return // 已开始写响应体，无法再回 JSON
		}
		rc, _, derr := c.DownloadReader(e.Path)
		if derr != nil {
			return
		}
		_, _ = io.Copy(fw, rc)
		rc.Close()
	}
}
