// Copyright 2026 The Marusya-Gemini Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/yawaflua/marusya-gemini/pkg/pluginsdk"
)

const pluginPageTimeout = 30 * time.Second

func (s *Server) handlePluginPage(w http.ResponseWriter, r *http.Request) {
	if s.plugins == nil {
		writeError(w, http.StatusConflict, errNoPlugins)
		return
	}
	id, page := r.PathValue("id"), r.PathValue("page")
	spec := s.plugins.PageSpec(id, page)
	if spec == nil {
		writeError(w, http.StatusNotFound, errors.New("страница плагина не найдена"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), pluginPageTimeout)
	defer cancel()
	res, err := s.plugins.PageRender(ctx, id, page)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Errorf("плагин не отдал страницу: %w", err))
		return
	}
	if spec.Mode == pluginsdk.PageModeHTML {
		writeJSON(w, http.StatusOK, map[string]any{
			"mode":   pluginsdk.PageModeHTML,
			"title":  spec.Title,
			"srcdoc": buildSandboxedPageHTML(spec.Title, res.HTML, res.Style, res.Script),
		})
		return
	}
	nodes := res.Nodes
	if nodes == nil {
		nodes = []pluginsdk.UINode{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"mode":  pluginsdk.PageModeUI,
		"title": spec.Title,
		"nodes": nodes,
	})
}

func (s *Server) handlePluginPageAction(w http.ResponseWriter, r *http.Request) {
	if s.plugins == nil {
		writeError(w, http.StatusConflict, errNoPlugins)
		return
	}
	id, page := r.PathValue("id"), r.PathValue("page")
	spec := s.plugins.PageSpec(id, page)
	if spec == nil || spec.Mode != pluginsdk.PageModeUI {
		writeError(w, http.StatusNotFound, errors.New("страница плагина не найдена"))
		return
	}
	var req struct {
		Action string         `json:"action"`
		Values map[string]any `json:"values"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Action) == "" {
		writeError(w, http.StatusBadRequest, errors.New("не указано действие"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), pluginHTTPTime)
	defer cancel()
	res, err := s.plugins.PageAction(ctx, id, page, req.Action, req.Values)
	if err != nil {
		writeError(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

var allowedProxyMethods = map[string]bool{
	http.MethodGet:    true,
	http.MethodHead:   true,
	http.MethodPost:   true,
	http.MethodPut:    true,
	http.MethodPatch:  true,
	http.MethodDelete: true,
}

var forbiddenProxyHeaders = map[string]bool{
	"cookie":          true,
	"authorization":   true,
	"host":            true,
	"origin":          true,
	"referer":         true,
	"x-marusya-panel": true,
	"set-cookie":      true,
}

// cleanPluginPath restricts proxy requests strictly to paths inside the plugin.
func cleanPluginPath(raw string) (string, string, error) {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "://") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\\\r\n\x00") {
		return "", "", errors.New("недопустимый путь запроса")
	}
	p, q, _ := strings.Cut(raw, "?")
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", "", errors.New("недопустимый путь запроса")
		}
	}
	cleaned := path.Clean("/" + p)
	if strings.HasSuffix(p, "/") && cleaned != "/" {
		cleaned += "/"
	}
	return cleaned, q, nil
}

// handlePluginProxy forwards a sandboxed HTML plugin iframe's request strictly
// to that plugin's own HTTP handler without exposing panel cookies or tokens.
func (s *Server) handlePluginProxy(w http.ResponseWriter, r *http.Request) {
	if s.plugins == nil {
		writeError(w, http.StatusConflict, errNoPlugins)
		return
	}
	id := r.PathValue("id")
	if s.plugins.HTTPSpec(id) == nil {
		writeError(w, http.StatusNotFound, errors.New("плагин не принимает HTTP-запросы"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPluginBody)
	var req struct {
		Method  string            `json:"method"`
		Path    string            `json:"path"`
		Headers map[string]string `json:"headers"`
		Body    string            `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("неверный запрос: %w", err))
		return
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	if !allowedProxyMethods[method] {
		writeError(w, http.StatusBadRequest, errors.New("метод не поддерживается"))
		return
	}
	cleanPath, query, err := cleanPluginPath(req.Path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	hdr := make(map[string][]string)
	for k, v := range req.Headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" || forbiddenProxyHeaders[lk] || isHop(lk) {
			continue
		}
		hdr[http.CanonicalHeaderKey(lk)] = []string{v}
	}
	ctx, cancel := context.WithTimeout(r.Context(), pluginHTTPTime)
	defer cancel()
	res, err := s.plugins.HTTP(ctx, id, pluginsdk.HTTPRequest{
		Method:     method,
		Path:       cleanPath,
		Query:      query,
		Header:     hdr,
		Body:       []byte(req.Body),
		RemoteAddr: r.RemoteAddr,
	})
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, context.DeadlineExceeded) {
			code = http.StatusGatewayTimeout
		}
		writeError(w, code, fmt.Errorf("плагин не ответил: %w", err))
		return
	}
	status := res.Status
	if status < 100 || status > 999 {
		status = http.StatusOK
	}
	ct := ""
	for k, vs := range res.Header {
		if strings.EqualFold(k, "Content-Type") && len(vs) > 0 {
			ct = vs[0]
			break
		}
	}
	if ct == "" && len(res.Body) > 0 {
		ct = http.DetectContentType(res.Body)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":       status,
		"ok":           status >= 200 && status < 300,
		"content_type": ct,
		"body":         string(res.Body),
	})
}

const sandboxCSP = "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:; connect-src 'none'; form-action 'none'; base-uri 'none'"

// buildSandboxedPageHTML wraps a plugin's custom HTML, CSS, and JS in an
// isolated document with strict CSP and a postMessage bridge (window.marusya).
func buildSandboxedPageHTML(title, bodyHTML, style, script string) string {
	safeStyle := escapeTagClose(style, "style")
	safeScript := escapeTagClose(script, "script")
	var b strings.Builder
	b.WriteString("<!doctype html><html lang=\"ru\"><head><meta charset=\"utf-8\">")
	b.WriteString("<meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">")
	b.WriteString("<meta http-equiv=\"Content-Security-Policy\" content=\"")
	b.WriteString(sandboxCSP)
	b.WriteString("\"><title>")
	b.WriteString(html.EscapeString(title))
	b.WriteString("</title><style>")
	b.WriteString(sandboxBaseCSS)
	if safeStyle != "" {
		b.WriteString("\n")
		b.WriteString(safeStyle)
	}
	b.WriteString("</style></head><body>")
	b.WriteString(bodyHTML)
	b.WriteString("<script>")
	b.WriteString(sandboxBridgeJS)
	b.WriteString("</script>")
	if safeScript != "" {
		b.WriteString("<script>")
		b.WriteString(safeScript)
		b.WriteString("</script>")
	}
	b.WriteString("</body></html>")
	return b.String()
}

func escapeTagClose(s, tag string) string {
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	needle := "</" + tag
	var out strings.Builder
	i := 0
	for {
		idx := strings.Index(lower[i:], needle)
		if idx < 0 {
			out.WriteString(s[i:])
			break
		}
		pos := i + idx
		out.WriteString(s[i:pos])
		out.WriteString("<\\/")
		out.WriteString(s[pos+2 : pos+len(needle)])
		i = pos + len(needle)
	}
	return out.String()
}

const sandboxBaseCSS = `:root{--bg:#fef7ff;--card:#f3edf7;--border:#cac4d0;--text:#1d1b20;--muted:#49454f;--primary:#6750a4;--on-primary:#ffffff;--ok:#146c2e;--warn:#7d5700;--err:#b3261e;color-scheme:light dark}
@media(prefers-color-scheme:dark){:root{--bg:#141218;--card:#211f26;--border:#49454f;--text:#e6e0e9;--muted:#cac4d0;--primary:#d0bcff;--on-primary:#381e72;--ok:#a6f3b8;--warn:#ffdea3;--err:#f2b8b5}}
*{box-sizing:border-box}body{margin:0;padding:4px 2px 16px;font:14px/1.5 system-ui,-apple-system,sans-serif;background:transparent;color:var(--text)}
button,input,select,textarea{font:inherit}`

const sandboxBridgeJS = `(function(){
  const pending = new Map();
  let seq = 0;
  window.addEventListener("message", (e) => {
    const d = e.data;
    if (!d || d.type !== "marusya-plugin-fetch-res") return;
    const p = pending.get(d.id);
    if (!p) return;
    pending.delete(d.id);
    if (d.error) p.reject(new Error(d.error));
    else p.resolve({
      ok: !!d.ok,
      status: d.status || 200,
      contentType: d.content_type || "",
      text: async () => d.body || "",
      json: async () => JSON.parse(d.body || "null")
    });
  });
  function req(path, opts) {
    opts = opts || {};
    const id = ++seq;
    let body = opts.body;
    const headers = Object.assign({}, opts.headers || {});
    if (body !== undefined && body !== null && typeof body !== "string") {
      body = JSON.stringify(body);
      if (!headers["Content-Type"]) headers["Content-Type"] = "application/json";
    }
    return new Promise((resolve, reject) => {
      pending.set(id, { resolve, reject });
      window.parent.postMessage({
        type: "marusya-plugin-fetch",
        id,
        path: String(path || "/"),
        method: String(opts.method || "GET").toUpperCase(),
        headers,
        body: body == null ? "" : String(body)
      }, "*");
    });
  }
  function resize() {
    const h = Math.max(document.documentElement.scrollHeight, document.body ? document.body.scrollHeight : 0, 120);
    window.parent.postMessage({ type: "marusya-plugin-resize", height: h }, "*");
  }
  window.marusya = Object.freeze({
    fetch: req,
    get: (path) => req(path, { method: "GET" }),
    post: (path, body) => req(path, { method: "POST", body }),
    put: (path, body) => req(path, { method: "PUT", body }),
    del: (path) => req(path, { method: "DELETE" }),
    toast: (text, error) => window.parent.postMessage({ type: "marusya-plugin-toast", text: String(text || ""), error: !!error }, "*"),
    resize
  });
  if (typeof ResizeObserver !== "undefined") {
    new ResizeObserver(resize).observe(document.documentElement);
  }
  window.addEventListener("load", resize);
})();`
