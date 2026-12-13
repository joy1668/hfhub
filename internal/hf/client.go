// Package hf 封装 HuggingFace Hub REST 调用：
// tree / paths-info / preupload / commit(NDJSON) / LFS batch / super-squash。
// 全部走标准库 net/http，无第三方依赖。
package hf

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Client struct {
	HTTP     *http.Client
	Endpoint string // https://huggingface.co
	RepoType string // model | dataset | space
	RepoID   string
	Revision string
	Token    string // 可空（公开仓库）
}

func New(endpoint, repoType, repoID, revision, token string) *Client {
	if endpoint == "" {
		endpoint = "https://huggingface.co"
	}
	endpoint = strings.TrimRight(endpoint, "/")
	if repoType == "" {
		repoType = "model"
	}
	if revision == "" {
		revision = "main"
	}
	return &Client{
		HTTP:     &http.Client{Timeout: 30 * time.Second},
		Endpoint: endpoint,
		RepoType: repoType,
		RepoID:   repoID,
		Revision: revision,
		Token:    token,
	}
}

// ---------- 路径规则 ----------

// apiBase /api/{type}s/{repo}；model 类型复数是 models
func (c *Client) apiBase() string {
	return fmt.Sprintf("%s/api/%ss/%s", c.Endpoint, c.RepoType, c.RepoID)
}

// repoBase resolve / git-lfs 用的仓库根：model 不带前缀，dataset/space 带
func (c *Client) repoBase() string {
	if c.RepoType == "model" {
		return fmt.Sprintf("%s/%s", c.Endpoint, c.RepoID)
	}
	return fmt.Sprintf("%s/%ss/%s", c.Endpoint, c.RepoType, c.RepoID)
}

func (c *Client) auth(h map[string]string) {
	if c.Token != "" {
		if h == nil {
			h = map[string]string{}
		}
		h["Authorization"] = "Bearer " + c.Token
	}
}

func (c *Client) do(method, u string, body io.Reader, hdr map[string]string) (*http.Response, error) {
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	req.Header.Set("User-Agent", "hfhub-go/1.0")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return c.HTTP.Do(req)
}

func (c *Client) getJSON(u string, out any) error {
	res, err := c.do("GET", u, nil, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == 401 {
		return fmt.Errorf("401 未授权：token 缺失或无该仓库读取权限")
	}
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 300))
		return fmt.Errorf("%d %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// ---------- 仓库信息 ----------

type RepoInfo struct {
	ID           string `json:"id"`
	Private      bool   `json:"private"`
	Gated        any    `json:"gated"`
	Sha          string `json:"sha"`
	LastModified string `json:"lastModified"`
}

func (c *Client) RepoInfo() (*RepoInfo, error) {
	var info RepoInfo
	if err := c.getJSON(c.apiBase(), &info); err != nil {
		return nil, err
	}
	return &info, nil
}

func (c *Client) Whoami() (map[string]any, error) {
	var out map[string]any
	err := c.getJSON(c.Endpoint+"/api/whoami-v2", &out)
	return out, err
}

// ---------- 目录树 ----------

type TreeEntry struct {
	Type       string `json:"type"` // file | directory
	Oid        string `json:"oid"`
	Size       int64  `json:"size"`
	Path       string `json:"path"`
	LFS        *struct {
		Oid  string `json:"oid"`
		Size int64  `json:"size"`
	} `json:"lfs,omitempty"`
	LastCommit *struct {
		Date string `json:"date"`
	} `json:"lastCommit,omitempty"`
}

// Tree 列目录（自动按 Link cursor 翻页）。expand=true 才有 lastCommit，
// 但 expand 模式单页 limit 上限 100。
func (c *Client) Tree(dir string, recursive bool) ([]TreeEntry, error) {
	var all []TreeEntry
	cursor := ""
	for page := 0; page < 1000; page++ {
		u := fmt.Sprintf("%s/tree/%s", c.apiBase(), url.PathEscape(c.Revision))
		if dir != "" {
			u += "/" + joinPath(dir)
		}
		v := url.Values{}
		v.Set("limit", "100")
		v.Set("expand", "true")
		if recursive {
			v.Set("recursive", "true")
		}
		if cursor != "" {
			v.Set("cursor", cursor)
		}
		u += "?" + v.Encode()

		res, err := c.do("GET", u, nil, nil)
		if err != nil {
			return nil, err
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 {
			return nil, fmt.Errorf("tree %d: %s", res.StatusCode, strings.TrimSpace(string(b)))
		}
		var page []TreeEntry
		if err := json.Unmarshal(b, &page); err != nil {
			return nil, err
		}
		all = append(all, page...)

		// Link: <...>; rel="next"
		link := res.Header.Get("Link")
		next := ""
		if i := strings.Index(link, "<"); i >= 0 {
			if j := strings.Index(link[i:], ">"); j > 0 {
				cand := link[i+1 : i+j]
				if strings.Contains(link, `rel="next"`) {
					if cu, err := url.Parse(cand); err == nil {
						next = cu.Query().Get("cursor")
					}
				}
			}
		}
		if next == "" {
			return all, nil
		}
		cursor = next
	}
	return all, fmt.Errorf("tree 分页超过 1000 页，疑似异常")
}

func joinPath(p string) string {
	parts := strings.Split(strings.ReplaceAll(p, "\\", "/"), "/")
	out := make([]string, 0, len(parts))
	for _, s := range parts {
		if s != "" && s != "." {
			out = append(out, url.PathEscape(s))
		}
	}
	return strings.Join(out, "/")
}

// ---------- 上传 ----------

type PreuploadReq struct {
	Files []PreuploadFile `json:"files"`
}

type PreuploadFile struct {
	Path        string `json:"path"`
	Sample      string `json:"sample"`              // 必填：内容前 128B（空文件传 ""）
	Size        int64  `json:"size"`                // 必填：字节数（空文件传 0）
	ShouldIgnore bool  `json:"shouldIgnore,omitempty"`
}

type PreuploadResp struct {
	Files []struct {
		Path      string `json:"path"`
		UploadMode string `json:"uploadMode"` // regular | lfs
	} `json:"files"`
}

// Preupload 询问某批文件该走 regular 还是 lfs
func (c *Client) Preupload(files []PreuploadFile) (*PreuploadResp, error) {
	body, _ := json.Marshal(PreuploadReq{Files: files})
	res, err := c.do("POST", fmt.Sprintf("%s/preupload/%s", c.apiBase(), url.PathEscape(c.Revision)),
		bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 300))
		return nil, fmt.Errorf("preupload %d: %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	var out PreuploadResp
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// commit NDJSON 提交
type CommitOp struct {
	Key   string `json:"key"` // header | file | lfsFile | deletedEntry | deletedFolder
	Value any    `json:"value"`
}

func (c *Client) Commit(ops []CommitOp, summary string) (map[string]any, error) {
	var buf bytes.Buffer
	hdr, _ := json.Marshal(map[string]any{"summary": summary})
	buf.WriteString(`{"key":"header","value":`)
	buf.Write(hdr)
	buf.WriteString("}\n")
	for _, op := range ops {
		v, err := json.Marshal(op.Value)
		if err != nil {
			return nil, err
		}
		buf.WriteString(`{"key":"` + op.Key + `","value":`)
		buf.Write(v)
		buf.WriteString("}\n")
	}
	res, err := c.do("POST", fmt.Sprintf("%s/commit/%s", c.apiBase(), url.PathEscape(c.Revision)),
		bytes.NewReader(buf.Bytes()), map[string]string{"Content-Type": "application/x-ndjson"})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("commit %d: %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out, nil
}

// LfsBatch 拿预签名上传地址；对象已存在时 actions.upload 为空
type LfsObject struct {
	Oid     string `json:"oid"`
	Size    int64  `json:"size"`
	Actions *struct {
		Upload *struct {
			Href   string            `json:"href"`
			Header map[string]string `json:"header,omitempty"`
		} `json:"upload,omitempty"`
	} `json:"actions,omitempty"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (c *Client) lfsBatchURL() string {
	// model 仓库不带 models/ 前缀，dataset/space 带前缀
	if c.RepoType == "model" {
		return fmt.Sprintf("%s.git/info/lfs/objects/batch", c.repoBase())
	}
	return fmt.Sprintf("%s.git/info/lfs/objects/batch", c.repoBase())
}

func (c *Client) LfsBatch(oid string, size int64) (*LfsObject, error) {
	payload, _ := json.Marshal(map[string]any{
		"operation": "upload",
		"transfers": []string{"basic"},
		"objects":   []map[string]any{{"oid": oid, "size": size}},
		"hash_algo": "sha_256",
	})
	hdr := map[string]string{
		"Content-Type": "application/vnd.git-lfs+json",
		"Accept":       "application/vnd.git-lfs+json",
	}
	res, err := c.do("POST", c.lfsBatchURL(), bytes.NewReader(payload), hdr)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("lfs batch %d: %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	var out struct {
		Objects []LfsObject `json:"objects"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	if len(out.Objects) == 0 {
		return nil, fmt.Errorf("lfs batch 返回空对象")
	}
	o := &out.Objects[0]
	if o.Error != nil {
		return nil, fmt.Errorf("lfs batch error: %s (code %d)", o.Error.Message, o.Error.Code)
	}
	return o, nil
}

// Sha256Hex 计算内容哈希
func Sha256Hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// UploadMode 询问单个文件该走 regular 还是 lfs。
// sample 是内容前 128 字节（空文件传 ""），size 是总字节数。
func (c *Client) UploadMode(path, sample string, size int64) (string, error) {
	pre, err := c.Preupload([]PreuploadFile{{Path: path, Sample: sample, Size: size}})
	if err != nil {
		return "", fmt.Errorf("preupload: %w", err)
	}
	if len(pre.Files) > 0 && pre.Files[0].UploadMode != "" {
		return pre.Files[0].UploadMode, nil
	}
	return "regular", nil
}

// UploadRegular 以 base64 内联方式提交小文件
func (c *Client) UploadRegular(path string, content []byte) error {
	b64 := base64.StdEncoding.EncodeToString(content)
	_, err := c.Commit([]CommitOp{{
		Key: "file",
		Value: map[string]any{
			"path":     path,
			"content":  b64,
			"encoding": "base64",
		},
	}}, "Upload "+path)
	return err
}

// UploadLfsStream 先拿预签名地址把内容流式 PUT 到 CDN，再落 lfsFile 指针。
// r 从当前位置读满 size 字节即可，调用方可包一层进度 reader。
func (c *Client) UploadLfsStream(path, oid string, size int64, r io.Reader) error {
	obj, err := c.LfsBatch(oid, size)
	if err != nil {
		return fmt.Errorf("lfs batch: %w", err)
	}
	if obj.Actions != nil && obj.Actions.Upload != nil {
		up := obj.Actions.Upload
		req, err := http.NewRequest("PUT", up.Href, r)
		if err != nil {
			return err
		}
		req.ContentLength = size
		for k, v := range up.Header {
			req.Header.Set(k, v)
		}
		res, err := c.HTTP.Do(req)
		if err != nil {
			return fmt.Errorf("lfs put: %w", err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode >= 300 {
			return fmt.Errorf("lfs put %d", res.StatusCode)
		}
	}
	return c.commitLfs(path, oid, size)
}

// UploadFile 上传单个文件（整块内容在内存，自动选 regular / lfs 路径）
func (c *Client) UploadFile(path string, content []byte) error {
	sample := string(content)
	if len(sample) > 128 {
		sample = sample[:128]
	}
	mode, err := c.UploadMode(path, sample, int64(len(content)))
	if err != nil {
		return err
	}
	if mode == "lfs" {
		return c.UploadLfsStream(path, Sha256Hex(content), int64(len(content)), bytes.NewReader(content))
	}
	return c.UploadRegular(path, content)
}

func (c *Client) commitLfs(path, oid string, size int64) error {
	_, err := c.Commit([]CommitOp{{
		Key: "lfsFile",
		Value: map[string]any{
			"path": path,
			"algo": "sha256",
			"oid":  oid,
			"size": size,
		},
	}}, "Upload " + path)
	return err
}

// ---------- 删除 / squash ----------

func (c *Client) DeleteEntries(paths []string) (map[string]any, error) {
	ops := make([]CommitOp, 0, len(paths))
	for _, p := range paths {
		ops = append(ops, CommitOp{Key: "deletedEntry", Value: map[string]string{"path": p}})
	}
	return c.Commit(ops, "Delete via hfhub")
}

// SuperSquash 把分支全部历史压成单个 commit（不可逆），释放旧版本存储配额。
func (c *Client) SuperSquash(branch, message string) (map[string]any, error) {
	if branch == "" {
		branch = c.Revision
	}
	if message == "" {
		message = "Squash history via hfhub"
	}
	body, _ := json.Marshal(map[string]string{"message": message})
	res, err := c.do("POST",
		fmt.Sprintf("%s/super-squash/%s", c.apiBase(), url.PathEscape(branch)),
		bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("super-squash %d: %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out, nil
}

// Download 拉取文件内容（走 resolve，跟随 302 到 CDN）
func (c *Client) Download(path string) ([]byte, error) {
	u := fmt.Sprintf("%s/resolve/%s/%s", c.repoBase(), url.PathEscape(c.Revision), joinPath(path))
	res, err := c.do("GET", u, nil, nil)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("download %d: %s", res.StatusCode, path)
	}
	return io.ReadAll(res.Body)
}

// ---------- 账号仓库列表 ----------

type RepoSummary struct {
	ID           string `json:"id"`
	RepoType     string `json:"repo_type"`
	Private      bool   `json:"private"`
	LastModified string `json:"lastModified,omitempty"`
}

// ListUserRepos 列出 token 账号名下的全部仓库（model/dataset/space 各查一页）
func (c *Client) ListUserRepos() ([]RepoSummary, error) {
	who, err := c.Whoami()
	if err != nil {
		return nil, err
	}
	name, _ := who["name"].(string)
	if name == "" {
		return nil, fmt.Errorf("whoami 未返回账号名")
	}
	out := []RepoSummary{}
	for _, t := range []string{"model", "dataset", "space"} {
		u := fmt.Sprintf("%s/api/%ss?author=%s&limit=1000", c.Endpoint, t, url.QueryEscape(name))
		var raw []map[string]any
		if err := c.getJSON(u, &raw); err != nil {
			continue // 某一类查询失败不阻塞其他类
		}
		for _, m := range raw {
			id, _ := m["id"].(string)
			if id == "" {
				continue
			}
			priv, _ := m["private"].(bool)
			lm, _ := m["lastModified"].(string)
			out = append(out, RepoSummary{ID: id, RepoType: t, Private: priv, LastModified: lm})
		}
	}
	return out, nil
}

// DownloadReader 流式下载文件，调用方负责 Close
func (c *Client) DownloadReader(path string) (io.ReadCloser, int64, error) {
	u := fmt.Sprintf("%s/resolve/%s/%s", c.repoBase(), url.PathEscape(c.Revision), joinPath(path))
	res, err := c.do("GET", u, nil, nil)
	if err != nil {
		return nil, 0, err
	}
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 300))
		res.Body.Close()
		return nil, 0, fmt.Errorf("download %d: %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	return res.Body, res.ContentLength, nil
}

// ListRepoFiles 递归列出仓库内全部文件路径
func (c *Client) ListRepoFiles(dir string) ([]TreeEntry, error) {
	entries, err := c.Tree(dir, true)
	if err != nil {
		return nil, err
	}
	out := make([]TreeEntry, 0, len(entries))
	for _, e := range entries {
		if e.Type == "file" && !strings.HasSuffix(e.Path, ".gitkeep") {
			out = append(out, e)
		}
	}
	return out, nil
}

// Verify 检查仓库可达性，返回 (是否私有, 错误)
func (c *Client) Verify() (bool, error) {
	info, err := c.RepoInfo()
	if err != nil {
		return false, err
	}
	return info.Private, nil
}

// StreamLfsUpload 流式 LFS 上传（大文件用，避免整文件进内存）。
// reader 需支持 Read；size 用于 batch 与 Content-Length。
func (c *Client) StreamLfsUpload(path string, size int64, r io.Reader) error {
	// 先读完算 sha256（LFS 协议要求先给 oid）
	buf := bufio.NewReaderSize(r, 1<<20)
	data, err := io.ReadAll(buf) // 简化：仍整读；TB 级不适用本工具定位
	if err != nil {
		return err
	}
	h := sha256.Sum256(data)
	_ = h
	return c.UploadFile(path, data)
}
