// Package api HTTP 接口：静态 UI + REST。
package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"hfhub/internal/hf"
	"hfhub/internal/sched"
	"hfhub/internal/store"
	"hfhub/internal/sync"
)

type Server struct {
	St      *store.Store
	Sched   *sched.Scheduler
	Runner  *syncer.Runner
	mux     *http.ServeMux
	prog    *progressStore
}

func New(st *store.Store, sc *sched.Scheduler, r *syncer.Runner) *Server {
	s := &Server{St: st, Sched: sc, Runner: r, mux: http.NewServeMux(), prog: newProgressStore()}
	s.routes()
	return s
}

func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/state", s.handleState)

	// tokens
	s.mux.HandleFunc("POST /api/tokens", s.handleTokenAdd)
	s.mux.HandleFunc("DELETE /api/tokens/{id}", s.handleTokenDelete)

	// storages
	s.mux.HandleFunc("POST /api/storages", s.handleStorageAdd)
	s.mux.HandleFunc("POST /api/storages/{id}", s.handleStorageUpdate)
	s.mux.HandleFunc("DELETE /api/storages/{id}", s.handleStorageDelete)
	s.mux.HandleFunc("POST /api/storages/{id}/verify", s.handleStorageVerify)
	s.mux.HandleFunc("POST /api/storages/{id}/squash", s.handleStorageSquash)
	s.mux.HandleFunc("GET /api/storages/{id}/tree", s.handleStorageTree)
	s.mux.HandleFunc("GET /api/storages/{id}/download", s.handleFileDownload)
	s.mux.HandleFunc("GET /api/storages/{id}/zip", s.handleFolderZip)
	s.mux.HandleFunc("GET /api/storages/{id}/progress", s.handleProgress)
	s.mux.HandleFunc("POST /api/storages/{id}/upload", s.handleFileUpload)
	s.mux.HandleFunc("POST /api/storages/{id}/mkdir", s.handleMkdir)
	s.mux.HandleFunc("DELETE /api/storages/{id}/file", s.handleFileDelete)
	s.mux.HandleFunc("GET /api/tokens/{id}/repos", s.handleTokenRepos)

	// jobs
	s.mux.HandleFunc("POST /api/jobs", s.handleJobAdd)
	s.mux.HandleFunc("POST /api/jobs/{id}", s.handleJobUpdate)
	s.mux.HandleFunc("DELETE /api/jobs/{id}", s.handleJobDelete)
	s.mux.HandleFunc("POST /api/jobs/{id}/run", s.handleJobRun)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

type okResp struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
	Result any    `json:"result,omitempty"`
}

// ---------- state ----------

func (s *Server) handleState(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{
		"tokens":   s.St.ListTokens(),
		"storages": s.St.ListStorages(),
		"jobs":     s.St.ListJobs(),
	})
}

// ---------- tokens ----------

func (s *Server) handleTokenAdd(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Label string `json:"label"`
		Value string `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.Value) == "" {
		writeJSON(w, 400, okResp{OK: false, Error: "label/value 必填"})
		return
	}
	t := s.St.AddToken(strings.TrimSpace(in.Label), strings.TrimSpace(in.Value))
	// 异步拉 whoami
	go func(id, val string) {
		c := hf.New("", "model", "a/b", "main", val)
		if who, err := c.Whoami(); err == nil {
			if name, ok := who["name"].(string); ok {
				s.St.SetTokenWho(id, name)
			}
		}
	}(t.ID, in.Value)
	writeJSON(w, 200, okResp{OK: true, Result: t})
}

func (s *Server) handleTokenDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	writeJSON(w, 200, okResp{OK: s.St.DeleteToken(id)})
}

// ---------- storages ----------

func (s *Server) handleStorageAdd(w http.ResponseWriter, r *http.Request) {
	var st store.Storage
	if err := json.NewDecoder(r.Body).Decode(&st); err != nil || st.RepoID == "" {
		writeJSON(w, 400, okResp{OK: false, Error: "repo_id 必填"})
		return
	}
	if st.RepoType == "" {
		st.RepoType = "model"
	}
	s.St.AddStorage(&st)
	writeJSON(w, 200, okResp{OK: true, Result: st})
}

func (s *Server) handleStorageUpdate(w http.ResponseWriter, r *http.Request) {
	var st store.Storage
	if err := json.NewDecoder(r.Body).Decode(&st); err != nil || st.RepoID == "" {
		writeJSON(w, 400, okResp{OK: false, Error: "repo_id 必填"})
		return
	}
	st.ID = r.PathValue("id")
	writeJSON(w, 200, okResp{OK: s.St.UpdateStorage(&st)})
}

func (s *Server) handleStorageDelete(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, okResp{OK: s.St.DeleteStorage(r.PathValue("id"))})
}

// handleStorageVerify 检查仓库可达性与私有状态
func (s *Server) handleStorageVerify(w http.ResponseWriter, r *http.Request) {
	st := s.St.GetStorage(r.PathValue("id"))
	if st == nil {
		writeJSON(w, 404, okResp{OK: false, Error: "storage 不存在"})
		return
	}
	token, _ := s.St.TokenValue(st.TokenID)
	c := hf.New(st.Endpoint, st.RepoType, st.RepoID, st.Revision, token)
	info, err := c.RepoInfo()
	if err != nil {
		writeJSON(w, 200, okResp{OK: false, Error: err.Error()})
		return
	}
	s.St.SetStorageVerify(st.ID, time.Now().Format(time.RFC3339))
	writeJSON(w, 200, okResp{OK: true, Result: map[string]any{
		"private": info.Private, "sha": info.Sha, "lastModified": info.LastModified,
	}})
}

// handleStorageSquash 压缩仓库历史
func (s *Server) handleStorageSquash(w http.ResponseWriter, r *http.Request) {
	st := s.St.GetStorage(r.PathValue("id"))
	if st == nil {
		writeJSON(w, 404, okResp{OK: false, Error: "storage 不存在"})
		return
	}
	token, _ := s.St.TokenValue(st.TokenID)
	c := hf.New(st.Endpoint, st.RepoType, st.RepoID, st.Revision, token)
	out, err := c.SuperSquash(st.Revision, "Squash via hfhub")
	if err != nil {
		writeJSON(w, 200, okResp{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, 200, okResp{OK: true, Result: out})
}

// handleStorageTree 浏览远端目录
func (s *Server) handleStorageTree(w http.ResponseWriter, r *http.Request) {
	st := s.St.GetStorage(r.PathValue("id"))
	if st == nil {
		writeJSON(w, 404, okResp{OK: false, Error: "storage 不存在"})
		return
	}
	token, _ := s.St.TokenValue(st.TokenID)
	c := hf.New(st.Endpoint, st.RepoType, st.RepoID, st.Revision, token)
	dir := r.URL.Query().Get("path")
	entries, err := c.Tree(dir, false)
	if err != nil {
		writeJSON(w, 200, okResp{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, 200, okResp{OK: true, Result: entries})
}

// handleFileDelete 删除远端文件
func (s *Server) handleFileDelete(w http.ResponseWriter, r *http.Request) {
	st := s.St.GetStorage(r.PathValue("id"))
	if st == nil {
		writeJSON(w, 404, okResp{OK: false, Error: "storage 不存在"})
		return
	}
	var in struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Path == "" {
		writeJSON(w, 400, okResp{OK: false, Error: "path 必填"})
		return
	}
	token, _ := s.St.TokenValue(st.TokenID)
	c := hf.New(st.Endpoint, st.RepoType, st.RepoID, st.Revision, token)
	out, err := c.DeleteEntries([]string{strings.Trim(in.Path, "/")})
	if err != nil {
		writeJSON(w, 200, okResp{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, 200, okResp{OK: true, Result: out})
}

// handleFileDownload 代理下载远端文件（私有仓库也走这里，流式转发）
func (s *Server) handleFileDownload(w http.ResponseWriter, r *http.Request) {
	st := s.St.GetStorage(r.PathValue("id"))
	if st == nil {
		writeJSON(w, 404, okResp{OK: false, Error: "storage 不存在"})
		return
	}
	path := strings.Trim(r.URL.Query().Get("path"), "/")
	if path == "" {
		writeJSON(w, 400, okResp{OK: false, Error: "path 必填"})
		return
	}
	token, _ := s.St.TokenValue(st.TokenID)
	c := hf.New(st.Endpoint, st.RepoType, st.RepoID, st.Revision, token)
	rc, size, err := c.DownloadReader(path)
	if err != nil {
		writeJSON(w, 200, okResp{OK: false, Error: err.Error()})
		return
	}
	defer rc.Close()
	name := path[strings.LastIndex(path, "/")+1:]
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename*=UTF-8''%s`, url.PathEscape(name)))
	if size > 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
	}
	_, _ = io.Copy(w, rc)
}

// handleMkdir 新建"文件夹"：git 无空目录，放 .gitkeep 占位
func (s *Server) handleMkdir(w http.ResponseWriter, r *http.Request) {
	st := s.St.GetStorage(r.PathValue("id"))
	if st == nil {
		writeJSON(w, 404, okResp{OK: false, Error: "storage 不存在"})
		return
	}
	var in struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, okResp{OK: false, Error: "参数错误"})
		return
	}
	dir := strings.Trim(in.Path, "/")
	dir = strings.TrimPrefix(dir, ".")
	if dir == "" {
		writeJSON(w, 400, okResp{OK: false, Error: "目录名必填"})
		return
	}
	token, _ := s.St.TokenValue(st.TokenID)
	c := hf.New(st.Endpoint, st.RepoType, st.RepoID, st.Revision, token)
	if err := c.UploadFile(dir+"/.gitkeep", []byte{}); err != nil {
		writeJSON(w, 200, okResp{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, 200, okResp{OK: true, Result: map[string]string{"path": dir}})
}

// handleTokenRepos 列出 token 账号名下全部 HF 仓库（供一键导入为存储）
func (s *Server) handleTokenRepos(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	val, tk := s.St.TokenValue(tid)
	if tk == nil {
		writeJSON(w, 404, okResp{OK: false, Error: "token 不存在"})
		return
	}
	c := hf.New("", "model", "", "main", val)
	repos, err := c.ListUserRepos()
	if err != nil {
		writeJSON(w, 200, okResp{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, 200, okResp{OK: true, Result: repos})
}

// ---------- jobs ----------

func (s *Server) handleJobAdd(w http.ResponseWriter, r *http.Request) {
	var j store.SyncJob
	if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
		writeJSON(w, 400, okResp{OK: false, Error: "参数错误"})
		return
	}
	if j.LocalDir == "" || j.StorageID == "" {
		writeJSON(w, 400, okResp{OK: false, Error: "storage_id / local_dir 必填"})
		return
	}
	if !sched.ValidCompress(j.Compress) {
		writeJSON(w, 400, okResp{OK: false, Error: "compress 只能是空、zip、targz"})
		return
	}
	s.St.AddJob(&j)
	writeJSON(w, 200, okResp{OK: true, Result: j})
}

func (s *Server) handleJobUpdate(w http.ResponseWriter, r *http.Request) {
	var j store.SyncJob
	if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
		writeJSON(w, 400, okResp{OK: false, Error: "参数错误"})
		return
	}
	j.ID = r.PathValue("id")
	if !sched.ValidCompress(j.Compress) {
		writeJSON(w, 400, okResp{OK: false, Error: "compress 只能是空、zip、targz"})
		return
	}
	writeJSON(w, 200, okResp{OK: s.St.UpdateJob(&j)})
}

func (s *Server) handleJobDelete(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, okResp{OK: s.St.DeleteJob(r.PathValue("id"))})
}

func (s *Server) handleJobRun(w http.ResponseWriter, r *http.Request) {
	if err := s.Sched.RunNow(r.PathValue("id")); err != nil {
		writeJSON(w, 200, okResp{OK: false, Error: err.Error()})
		return
	}
	writeJSON(w, 200, okResp{OK: true})
}
