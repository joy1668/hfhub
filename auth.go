package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
)

// basicAuth 为整个站点加 HTTP Basic 认证，用户名口令用常量时间比较，
// 避免逐字节比较泄漏前缀信息。
func basicAuth(next http.Handler, user, pass string) http.Handler {
	wantUser := sha256.Sum256([]byte(user))
	wantPass := sha256.Sum256([]byte(pass))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /health 留给容器健康检查，不暴露任何状态，可匿名访问
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
			return
		}
		if u, p, ok := r.BasicAuth(); ok {
			gotUser := sha256.Sum256([]byte(u))
			gotPass := sha256.Sum256([]byte(p))
			userOK := subtle.ConstantTimeCompare(gotUser[:], wantUser[:]) == 1
			passOK := subtle.ConstantTimeCompare(gotPass[:], wantPass[:]) == 1
			if userOK && passOK {
				next.ServeHTTP(w, r)
				return
			}
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="hfhub", charset="UTF-8"`)
		http.Error(w, "401 未授权：需要正确的用户名和密码", http.StatusUnauthorized)
	})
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
