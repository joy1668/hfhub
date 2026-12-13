package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// auth 负责页面登录：表单提交账号密码，校验通过后下发签名 Cookie，
// 浏览器随后每个请求带上 Cookie 即可访问。不再使用 HTTP Basic 弹窗。
type auth struct {
	user string
	pass string
	key  [32]byte
	tpl  *template.Template

	mu    sync.Mutex
	fails map[string]*failRec // 按来源 IP 记录失败次数，简单暴力破解节流
}

type failRec struct {
	count int
	until time.Time
}

const (
	sessionCookie = "hfhub_session"
	sessionTTL    = 7 * 24 * time.Hour
	maxFails      = 5
	failWindow    = 5 * time.Minute
)

func newAuth(user, pass string) *auth {
	// 会话签名密钥由账号口令派生，口令一换所有旧会话自动失效
	k := sha256.Sum256([]byte("hfhub-session\x00" + user + "\x00" + pass))
	a := &auth{user: user, pass: pass, key: k, fails: map[string]*failRec{}}
	// 嵌入不可用时静默降级，登录页会返回 500（仅 API 模式才会发生）
	if t, err := template.ParseFS(embedded, "web/login.html"); err == nil {
		a.tpl = t
	}
	return a
}

// token 生成「过期时间戳.HMAC」形式的签名会话串，无状态、重启不失效。
func (a *auth) token(exp int64) string {
	mac := hmac.New(sha256.New, a.key[:])
	fmt.Fprintf(mac, "v1:%d", exp)
	return strconv.FormatInt(exp, 10) + "." + hex.EncodeToString(mac.Sum(nil))
}

func (a *auth) tokenValid(v string) bool {
	expStr, sig, ok := strings.Cut(v, ".")
	if !ok {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	mac := hmac.New(sha256.New, a.key[:])
	fmt.Fprintf(mac, "v1:%d", exp)
	want, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(mac.Sum(nil), want) == 1
}

// credentialsMatch 用常量时间比较校验账号口令。
func (a *auth) credentialsMatch(user, pass string) bool {
	wantUser := sha256.Sum256([]byte(a.user))
	wantPass := sha256.Sum256([]byte(a.pass))
	gotUser := sha256.Sum256([]byte(user))
	gotPass := sha256.Sum256([]byte(pass))
	u := subtle.ConstantTimeCompare(gotUser[:], wantUser[:]) == 1
	p := subtle.ConstantTimeCompare(gotPass[:], wantPass[:]) == 1
	return u && p
}

func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func (a *auth) throttled(ip string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	rec := a.fails[ip]
	if rec == nil {
		return false
	}
	if time.Now().After(rec.until) {
		delete(a.fails, ip)
		return false
	}
	return rec.count >= maxFails
}

func (a *auth) recordFail(ip string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	// 来源 IP 多时清理已过期记录，防止 map 无界增长
	if len(a.fails) > 4096 {
		for k, v := range a.fails {
			if now.After(v.until) {
				delete(a.fails, k)
			}
		}
	}
	rec := a.fails[ip]
	if rec == nil || now.After(rec.until) {
		rec = &failRec{}
		a.fails[ip] = rec
	}
	rec.count++
	rec.until = now.Add(failWindow)
}

func (a *auth) clearFail(ip string) {
	a.mu.Lock()
	delete(a.fails, ip)
	a.mu.Unlock()
}

// relNext 把站内绝对路径转成相对登录页的路径。登录页可能挂在反向代理前缀下
// （如 /api/app-market/panel/hfhub/proxy/login），而服务端只看到剥离前缀后的
// /login，因此不能回跳绝对路径——那会丢掉前缀。相对形式由浏览器按登录页所在
// 目录解析，根部署与前缀部署都成立。只接受站内路径，防开放重定向。
func relNext(next string) string {
	n := strings.TrimPrefix(strings.TrimSpace(next), "/")
	if n == "" || strings.HasPrefix(n, "/") || strings.Contains(n, "..") || strings.ContainsAny(n, "\\\r\n") {
		return "./"
	}
	if n[0] == '?' || n[0] == '#' {
		return "./" + n
	}
	head := n
	if i := strings.IndexAny(head, "?#"); i >= 0 {
		head = head[:i]
	}
	// 首段形如 scheme: 的一律视为外链（http:、javascript: 等）
	if strings.Contains(head, ":") {
		return "./"
	}
	// 回跳目标是登录页自身会造成重定向循环
	if head == "login" || strings.HasPrefix(head, "login/") {
		return "./"
	}
	return n
}

func (a *auth) renderLogin(w http.ResponseWriter, code int, errMsg, next, user string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	if a.tpl == nil {
		http.Error(w, "登录页不可用", http.StatusInternalServerError)
		return
	}
	_ = a.tpl.ExecuteTemplate(w, "login.html", map[string]string{
		"Error": errMsg,
		"Next":  relNext(next),
		"User":  user,
	})
}

func (a *auth) setCookie(w http.ResponseWriter, r *http.Request) {
	exp := time.Now().Add(sessionTTL).Unix()
	c := &http.Cookie{
		Name:     sessionCookie,
		Value:    a.token(exp),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Expires:  time.Unix(exp, 0),
		MaxAge:   int(sessionTTL.Seconds()),
	}
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		c.Secure = true
	}
	http.SetCookie(w, c)
}

func (a *auth) authed(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	return a.tokenValid(c.Value)
}

func wantsJSON(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		return true
	}
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		return true
	}
	return r.Header.Get("X-Requested-With") == "fetch"
}

// Handler 包裹业务 handler：健康检查匿名、登录相关放行，其余按 Cookie 判定。
func (a *auth) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
			return

		case r.URL.Path == "/login":
			if r.Method == http.MethodPost {
				a.handleLogin(w, r)
				return
			}
			if a.authed(r) {
				redirectRel(w, relNext(r.URL.Query().Get("next")))
				return
			}
			a.renderLogin(w, http.StatusOK, "", r.URL.Query().Get("next"), "")
			return

		case r.URL.Path == "/login.html":
			// 模板文件不对外暴露原始内容
			http.NotFound(w, r)
			return

		case r.URL.Path == "/logout":
			http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
			redirectRel(w, "./login")
			return

		case a.authed(r):
			next.ServeHTTP(w, r)
			return
		}

		if wantsJSON(r) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error":"未登录或会话已过期","login":"login"}`))
			return
		}
		// 相对路径跳转：按当前目录深度回退到根再进 login，兼容深层路径与反代前缀。
		target := upToRoot(r.URL.Path) + "login"
		if n := relNext(r.URL.RequestURI()); n != "./" {
			target += "?next=" + urlQueryEscape(n)
		}
		redirectRel(w, target)
	})
}

// redirectRel 下发 303 相对跳转。不能用 http.Redirect：它会把相对 Location
// 按请求路径拼成绝对路径，从而丢掉反向代理前缀；这里直接写头，保留相对形式
// 由浏览器自行解析。Location 里的非 ASCII 先做 %XX 编码。
func redirectRel(w http.ResponseWriter, target string) {
	var b strings.Builder
	for _, c := range []byte(target) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			b.WriteByte(c)
		case strings.IndexByte("-_.~/?&=%#:@!$'()*+,;", c) >= 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	w.Header().Set("Location", b.String())
	w.WriteHeader(http.StatusSeeOther)
}

func (a *auth) handleLogin(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		a.renderLogin(w, http.StatusBadRequest, "请求解析失败", "", "")
		return
	}
	user := strings.TrimSpace(r.PostFormValue("username"))
	pass := r.PostFormValue("password")
	next := relNext(r.PostFormValue("next"))
	ip := clientIP(r)

	if a.throttled(ip) {
		a.renderLogin(w, http.StatusTooManyRequests, "尝试次数过多，请稍后再试", next, user)
		return
	}
	if !a.credentialsMatch(user, pass) {
		a.recordFail(ip)
		log.Printf("登录失败: 用户 %q 来源 %s", user, ip)
		a.renderLogin(w, http.StatusUnauthorized, "用户名或密码不正确", next, user)
		return
	}

	a.clearFail(ip)
	a.setCookie(w, r)
	// 同样用相对跳转：http.Redirect 会把 "x/y" 按 /login 目录拼成 "/x/y"，
	// 反代前缀部署下就丢掉了前缀。redirectRel 原样下发，由浏览器解析。
	redirectRel(w, next)
}

// upToRoot 按请求路径的目录深度返回 "../" 串，用于构造相对跳转，
// 使深层路径未登录时也能回到根下的登录页（如 /x/y → ../login，而不是
// 相对同级资源的 /x/login）。挂反向代理前缀时，服务端看到的是剥离前缀后的
// 路径，相对回退同样落在应用根内；iframe 内的 API 401 由前端 relNext 兜底。
func upToRoot(p string) string {
	segs := 0
	for _, s := range strings.Split(p, "/") {
		if s != "" {
			segs++
		}
	}
	if !strings.HasSuffix(p, "/") && segs > 0 {
		segs-- // 末段是文件/资源名，目录深度不含它
	}
	return strings.Repeat("../", segs)
}

// urlQueryEscape 仅用于 next 参数编码，避免额外导入 net/url。
func urlQueryEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '-' || c == '_' || c == '.' || c == '~' || c == '/' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// isLoopbackAddr 判断监听地址是否只绑回环接口。
// 空 host（如 ":8787"）和 0.0.0.0/:: 视为对外。
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
