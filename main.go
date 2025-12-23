package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/genai"
)

// RuntimeConfig holds values that may be edited in the admin UI.
type RuntimeConfig struct {
	TargetURL        string            `json:"target_url"`
	APIKey           string            `json:"api_key"`
	ModelMap         map[string]string `json:"model_map"`
	IgnoreCertErrors bool              `json:"ignore_cert_errors"`
	Providers        []Provider        `json:"providers"`
}

// Provider represents an external API provider.
type Provider struct {
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	TargetURL string            `json:"target_url"`
	APIKey    string            `json:"api_key"`
	ModelMap  map[string]string `json:"model_map"`
}

// AdminCredentials stores the single admin account.
type AdminCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// PersistedState wraps config and credentials saved to disk.
type PersistedState struct {
	Config      RuntimeConfig    `json:"config"`
	Credentials AdminCredentials `json:"credentials"`
}

// ServerState stores live config and sessions.
type ServerState struct {
	mu        sync.RWMutex
	config    RuntimeConfig
	creds     AdminCredentials
	sessions  map[string]time.Time
	statePath string
}

const (
	configPath      = "config.json"
	sessionCookie   = "aiproxy_admin_session"
	sessionDuration = 24 * time.Hour
)

var insecureTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	if t.TLSClientConfig == nil {
		t.TLSClientConfig = &tls.Config{}
	}
	t.TLSClientConfig.InsecureSkipVerify = true
	return t
}()

// loadOrInitState loads config and admin credentials from disk.
// If the config file is missing, it boots with env vars and generates random admin credentials.
func loadOrInitState() (*ServerState, bool) {
	fromFile := PersistedState{}
	data, err := os.ReadFile(configPath)
	if err == nil {
		if err := json.Unmarshal(data, &fromFile); err != nil {
			log.Fatalf("Failed to parse %s: %v", configPath, err)
		}
		if fromFile.Config.ModelMap == nil {
			fromFile.Config.ModelMap = map[string]string{}
		}
		if fromFile.Config.Providers == nil {
			fromFile.Config.Providers = []Provider{}
		}
		// Ensure maps in providers are initialized
		for i := range fromFile.Config.Providers {
			if fromFile.Config.Providers[i].ModelMap == nil {
				fromFile.Config.Providers[i].ModelMap = map[string]string{}
			}
		}
		return &ServerState{
			config:    fromFile.Config,
			creds:     fromFile.Credentials,
			sessions:  map[string]time.Time{},
			statePath: configPath,
		}, false
	}

	// Initialize from environment
	targetURL := os.Getenv("TARGET_API_URL")
	apiKey := os.Getenv("TARGET_API_KEY")
	if targetURL == "" {
		log.Fatal("Error: TARGET_API_URL environment variable is required when no config.json exists.")
	}

	username := "admin-" + randomString(6)
	password := randomString(14)

	initConfig := RuntimeConfig{
		TargetURL: targetURL,
		APIKey:    apiKey,
		ModelMap:  map[string]string{},
		Providers: []Provider{},
	}
	creds := AdminCredentials{Username: username, Password: password}
	state := &ServerState{
		config:    initConfig,
		creds:     creds,
		sessions:  map[string]time.Time{},
		statePath: configPath,
	}

	if err := state.persist(); err != nil {
		log.Fatalf("Failed to write %s: %v", configPath, err)
	}

	return state, true
}

// persist saves config and credentials to disk.
func (s *ServerState) persist() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	blob, err := json.MarshalIndent(PersistedState{Config: s.config, Credentials: s.creds}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.statePath, blob, 0600)
}

// randomString returns a URL-safe random string of n characters.
func randomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		log.Fatalf("failed to generate random string: %v", err)
	}
	// Base64 without padding then trim.
	return base64.RawURLEncoding.EncodeToString(b)[:n]
}

// getConfig returns a copy of current runtime config.
func (s *ServerState) getConfig() RuntimeConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cfg := s.config
	if cfg.ModelMap == nil {
		cfg.ModelMap = map[string]string{}
	}
	if cfg.Providers == nil {
		cfg.Providers = []Provider{}
	}
	return cfg
}

// supportsThinking reports whether the target URL likely supports thinking payloads.
// Gemini endpoints are strict and do not allow the "thinking" or "thinking_budget" fields.
func supportsThinking(targetURL string) bool {
	// Gemini Native API (via SDK) supports thinking
	if strings.Contains(targetURL, "generateContent") {
		return true
	}
	return !strings.Contains(targetURL, "generativelanguage.googleapis.com")
}

// resolveProvider returns the target URL, API key, and backend model name for a given user model.
func (s *ServerState) resolveProvider(userModel string) (string, string, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// 1. Check Providers
	for _, p := range s.config.Providers {
		if backendModel, ok := p.ModelMap[userModel]; ok {
			// Found a match in this provider
			targetURL := p.TargetURL
			// Handle {model} placeholder in URL
			targetURL = strings.ReplaceAll(targetURL, "{model}", backendModel)
			return targetURL, p.APIKey, backendModel
		}
	}

	// 2. Fallback to global default
	backendModel := userModel
	if mapped, ok := s.config.ModelMap[userModel]; ok && mapped != "" {
		backendModel = mapped
	}
	
	targetURL := s.config.TargetURL
	// Also support {model} in default URL if needed, though usually not for standard OpenAI
	targetURL = strings.ReplaceAll(targetURL, "{model}", backendModel)

	return targetURL, s.config.APIKey, backendModel
}

// updateConfig applies new values and persists them.
func (s *ServerState) updateConfig(cfg RuntimeConfig) error {
	s.mu.Lock()
	s.config = cfg
	s.mu.Unlock()
	return s.persist()
}

// getHTTPClient returns a client configured according to current settings.
func (s *ServerState) getHTTPClient() *http.Client {
	cfg := s.getConfig()
	if cfg.IgnoreCertErrors {
		return &http.Client{Transport: insecureTransport}
	}
	return &http.Client{}
}

// applyModelMapping returns backend model for requested model.
func applyModelMapping(cfg RuntimeConfig, requested string) string {
	if mapped, ok := cfg.ModelMap[requested]; ok && mapped != "" {
		return mapped
	}
	return requested
}

// createSession issues a new session token.
func (s *ServerState) createSession() string {
	token := randomString(32)
	deadline := time.Now().Add(sessionDuration)
	s.mu.Lock()
	s.sessions[token] = deadline
	s.mu.Unlock()
	return token
}

// validateSession checks cookie token validity.
func (s *ServerState) validateSession(r *http.Request) bool {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	token := cookie.Value
	now := time.Now()
	s.mu.Lock()
	expiry, ok := s.sessions[token]
	if ok && expiry.After(now) {
		s.mu.Unlock()
		return true
	}
	if ok {
		delete(s.sessions, token)
	}
	s.mu.Unlock()
	return false
}

// invalidateSession deletes a session token.
func (s *ServerState) invalidateSession(token string) {
	s.mu.Lock()
	delete(s.sessions, token)
	s.mu.Unlock()
}

// requireAuth ensures only logged-in admin may access.
func (s *ServerState) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.validateSession(r) {
			http.Redirect(w, r, "/admin/login", http.StatusFound)
			return
		}
		next(w, r)
	}
}

// handleLogin renders login page and verifies credentials.
func (s *ServerState) handleLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, loginPageHTML(""))
	case http.MethodPost:
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		user := strings.TrimSpace(r.Form.Get("username"))
		pass := strings.TrimSpace(r.Form.Get("password"))
		s.mu.RLock()
		valid := (user == s.creds.Username && pass == s.creds.Password)
		s.mu.RUnlock()
		if !valid {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, loginPageHTML("登录失败，请重试"))
			return
		}
		token := s.createSession()
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookie,
			Value:    token,
			Path:     "/",
			HttpOnly: true,
			Secure:   false,
			Expires:  time.Now().Add(sessionDuration),
		})
		http.Redirect(w, r, "/admin", http.StatusFound)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleLogout clears session.
func (s *ServerState) handleLogout(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(sessionCookie)
	if err == nil {
		s.invalidateSession(cookie.Value)
		cookie.Expires = time.Unix(0, 0)
		cookie.MaxAge = -1
		http.SetCookie(w, cookie)
	}
	http.Redirect(w, r, "/admin/login", http.StatusFound)
}

// handleAdminPage renders the settings UI.
func (s *ServerState) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	cfg := s.getConfig()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, adminPageHTML(cfg))
}

// handleSaveSettings updates target URL and API key.
func (s *ServerState) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}
	cfg := s.getConfig()
	newURL := strings.TrimSpace(r.Form.Get("target_url"))
	newKey := strings.TrimSpace(r.Form.Get("api_key"))
	ignoreCert := r.Form.Get("ignore_cert_errors") == "on"

	if newURL == "" {
		http.Error(w, "目标地址不能为空", http.StatusBadRequest)
		return
	}
	cfg.TargetURL = newURL
	cfg.APIKey = newKey
	cfg.IgnoreCertErrors = ignoreCert

	if err := s.updateConfig(cfg); err != nil {
		http.Error(w, "保存失败", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusFound)
}

// handleSaveModels updates model mapping table.
func (s *ServerState) handleSaveModels(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}
	raw := r.Form.Get("model_map")
	mapping := map[string]string{}
	lines := strings.Split(raw, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}
		front := strings.TrimSpace(parts[0])
		back := strings.TrimSpace(parts[1])
		if front != "" && back != "" {
			mapping[front] = back
		}
	}
	cfg := s.getConfig()
	cfg.ModelMap = mapping
	if err := s.updateConfig(cfg); err != nil {
		http.Error(w, "保存失败", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusFound)
}

// handleSaveProviders updates the providers list.
func (s *ServerState) handleSaveProviders(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	raw := r.Form.Get("providers_json")
	var providers []Provider
	if err := json.Unmarshal([]byte(raw), &providers); err != nil {
		http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}

	cfg := s.getConfig()
	cfg.Providers = providers
	if err := s.updateConfig(cfg); err != nil {
		http.Error(w, "保存失败", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusFound)
}

// handleSaveRoutes updates model routing table.
// Deprecated: Routes are now handled within providers. This handler is kept for backward compatibility or removal.
func (s *ServerState) handleSaveRoutes(w http.ResponseWriter, r *http.Request) {
	// No-op or removal
	http.Redirect(w, r, "/admin", http.StatusFound)
}

// loginPageHTML renders a minimal login page.
func loginPageHTML(msg string) string {
	if msg != "" {
		msg = fmt.Sprintf(`<div class="msg">%s</div>`, msg)
	}
	return `<!DOCTYPE html>
<html lang="zh-CN">
<head>
	<meta charset="UTF-8" />
	<title>AIProxy Admin Login</title>
	<style>
		body { font-family: Arial, sans-serif; background:#0b1021; color:#e5e7eb; display:flex; align-items:center; justify-content:center; height:100vh; margin:0; }
		.card { background:#11172f; padding:32px; border-radius:12px; width:360px; box-shadow:0 12px 48px rgba(0,0,0,0.45); }
		h1 { margin-top:0; font-size:22px; }
		label { display:block; margin:12px 0 6px; font-size:14px; color:#9ca3af; }
		input { width:100%; padding:10px 12px; border-radius:8px; border:1px solid #1f2937; background:#0d1325; color:#e5e7eb; }
		button { width:100%; margin-top:18px; padding:12px; border:none; border-radius:10px; background:#2563eb; color:#fff; font-weight:600; cursor:pointer; }
		button:hover { background:#1d4ed8; }
		.msg { margin-top:12px; padding:10px; background:#312e81; border-radius:8px; color:#c7d2fe; font-size:13px; }
	</style>
</head>
<body>
	<div class="card">
		<h1>管理员登录</h1>
		` + msg + `
		<form method="POST" action="/admin/login">
			<label>用户名</label>
			<input name="username" autocomplete="username" />
			<label>密码</label>
			<input name="password" type="password" autocomplete="current-password" />
			<button type="submit">登录</button>
		</form>
	</div>
</body>
</html>`
}

// adminPageHTML renders the admin dashboard.
func adminPageHTML(cfg RuntimeConfig) string {
	var builder strings.Builder
	for k, v := range cfg.ModelMap {
		builder.WriteString(k)
		builder.WriteString("=")
		builder.WriteString(v)
		builder.WriteString("\n")
	}
	mappingText := builder.String()

	providersJSON, _ := json.Marshal(cfg.Providers)
	if len(cfg.Providers) == 0 {
		providersJSON = []byte("[]")
	}

	return `<!DOCTYPE html>
<html lang="zh-CN">
<head>
	<meta charset="UTF-8" />
	<title>AIProxy Admin</title>
	<style>
		:root { --bg:#050915; --panel:#0f172a; --accent:#22d3ee; --muted:#94a3b8; --border:#1f2937; }
		body { margin:0; background:linear-gradient(135deg,#050915,#0b1224 60%,#050915); color:#e2e8f0; font-family: "Segoe UI", sans-serif; min-height:100vh; }
		header { padding:20px 28px; display:flex; align-items:center; justify-content:space-between; }
		.brand { font-weight:700; font-size:20px; letter-spacing:0.5px; }
		.btn { background:var(--accent); color:#0b1224; border:none; border-radius:10px; padding:10px 14px; cursor:pointer; font-weight:700; }
		.btn:hover { opacity:0.9; }
		.btn-danger { background:#ef4444; color:#fff; }
		.btn-secondary { background:#334155; color:#e2e8f0; }
		.grid { display:grid; grid-template-columns:1fr 1fr; gap:18px; padding:0 28px 28px; }
		.card { background:var(--panel); border:1px solid var(--border); border-radius:14px; padding:18px 18px 22px; box-shadow:0 18px 60px rgba(0,0,0,0.35); }
		.full-width { grid-column: span 2; }
		h2 { margin:0 0 10px; font-size:18px; display:flex; justify-content:space-between; align-items:center; }
		label { display:block; font-size:13px; color:var(--muted); margin:12px 0 6px; }
		input, textarea { width:100%; background:#0b1324; border:1px solid var(--border); border-radius:10px; color:#e2e8f0; padding:10px 12px; font-size:14px; box-sizing: border-box; }
		textarea { min-height:120px; resize:vertical; font-family: monospace; }
		form .btn { margin-top:14px; }
		small { color:var(--muted); display:block; margin-top:4px; }
		
		.provider-list { display:flex; flex-direction:column; gap:16px; }
		.provider-card { background:#1e293b; padding:16px; border-radius:10px; border:1px solid #334155; }
		.provider-header { display:flex; justify-content:space-between; margin-bottom:12px; }
		.provider-header h3 { margin:0; font-size:16px; color:var(--accent); }
	</style>
</head>
<body>
	<header>
		<div class="brand">AI Proxy 管理后台</div>
		<form method="POST" action="/admin/logout" style="margin:0;">
			<button class="btn" type="submit">退出登录</button>
		</form>
	</header>
	<div class="grid">
		<div class="card">
			<h2>默认目标 API 设置</h2>
			<form method="POST" action="/admin/save-settings">
				<label>目标 API 地址</label>
				<input name="target_url" value="` + htmlEscape(cfg.TargetURL) + `" required />
				<label>API Key（可选）</label>
				<input name="api_key" value="` + htmlEscape(cfg.APIKey) + `" />
				<div style="margin-top:12px; display:flex; align-items:center;">
					<input type="checkbox" name="ignore_cert_errors" id="ignore_cert_errors" style="width:auto; margin-right:8px;" ` + checked(cfg.IgnoreCertErrors) + ` />
					<label for="ignore_cert_errors" style="margin:0; cursor:pointer;">忽略证书错误 (不安全)</label>
				</div>
				<button class="btn" type="submit">保存设置</button>
			</form>
		</div>
		<div class="card">
			<h2>全局模型映射 (Legacy)</h2>
			<form method="POST" action="/admin/save-models">
				<label>前端模型 = 实际调用模型</label>
				<textarea name="model_map" placeholder="user-facing=backend-model">` + htmlEscape(mappingText) + `</textarea>
				<small>未匹配到特定供应商时使用的默认映射</small>
				<button class="btn" type="submit">保存映射</button>
			</form>
		</div>
		
		<div class="card full-width">
			<h2>
				多供应商配置 
				<button class="btn btn-secondary" type="button" onclick="addProvider()">+ 添加供应商</button>
			</h2>
			<div id="providers-container" class="provider-list"></div>
			
			<form method="POST" action="/admin/save-providers" id="providers-form">
				<input type="hidden" name="providers_json" id="providers_json">
				<button class="btn" type="button" onclick="submitProviders()">保存所有供应商配置</button>
			</form>
		</div>
	</div>

	<script>
		let providers = ` + string(providersJSON) + `;
		
		// Pre-process providers to have a stable array for mappings
		providers.forEach(p => {
			if (!p.mappings) {
				p.mappings = Object.entries(p.model_map || {}).map(([k, v]) => ({u: k, b: v}));
			}
		});

		function renderProviders() {
			const container = document.getElementById('providers-container');
			container.innerHTML = providers.map((p, index) => {
				let mappingsHtml = (p.mappings || []).map((m, mIndex) => {
					return '<div style="display:flex; gap:8px; margin-bottom:8px;">' +
						'<input value="' + (m.u || '') + '" onchange="updateMapping(' + index + ', ' + mIndex + ', \'u\', this.value)" placeholder="User Model" style="flex:1">' +
						'<input value="' + (m.b || '') + '" onchange="updateMapping(' + index + ', ' + mIndex + ', \'b\', this.value)" placeholder="Backend Model" style="flex:1">' +
						'<button class="btn btn-danger" style="padding:8px 12px;" onclick="removeMapping(' + index + ', ' + mIndex + ')">X</button>' +
					'</div>';
				}).join('');

				return '<div class="provider-card">' +
					'<div class="provider-header">' +
						'<h3>供应商 #' + (index + 1) + '</h3>' +
						'<button class="btn btn-danger" style="padding:4px 8px; font-size:12px;" onclick="removeProvider(' + index + ')">删除</button>' +
					'</div>' +
					'<div style="display:grid; grid-template-columns:1fr 1fr; gap:12px;">' +
						'<div>' +
							'<label>名称 (ID)</label>' +
							'<input value="' + (p.name || '') + '" onchange="updateProvider(' + index + ', \'name\', this.value)" placeholder="例如: Volcengine">' +
						'</div>' +
						'<div>' +
							'<label>API Key</label>' +
							'<input value="' + (p.api_key || '') + '" onchange="updateProvider(' + index + ', \'api_key\', this.value)" placeholder="sk-..." type="password">' +
						'</div>' +
					'</div>' +
					'<label>目标 URL (支持 {model} 占位符)</label>' +
					'<input value="' + (p.target_url || '') + '" onchange="updateProvider(' + index + ', \'target_url\', this.value)" placeholder="https://api.example.com/v1/chat/completions">' +
					'<label>模型映射 (User Model = Backend Model)</label>' +
					'<div style="background:#0b1324; padding:12px; border-radius:8px; border:1px solid var(--border);">' +
						mappingsHtml +
						'<button class="btn btn-secondary" style="width:100%; margin-top:8px;" onclick="addMapping(' + index + ')">+ 添加映射</button>' +
					'</div>' +
				'</div>';
			}).join('');
		}

		function addProvider() {
			providers.push({
				id: "provider-" + Date.now(),
				name: "",
				target_url: "",
				api_key: "",
				model_map: {},
				mappings: []
			});
			renderProviders();
		}

		function removeProvider(index) {
			if(confirm('确定要删除这个供应商吗？')) {
				providers.splice(index, 1);
				renderProviders();
			}
		}

		function updateProvider(index, field, value) {
			providers[index][field] = value;
		}
		
		function addMapping(pIndex) {
			if (!providers[pIndex].mappings) providers[pIndex].mappings = [];
			providers[pIndex].mappings.push({u: '', b: ''});
			renderProviders();
		}
		
		function removeMapping(pIndex, mIndex) {
			providers[pIndex].mappings.splice(mIndex, 1);
			renderProviders();
		}
		
		function updateMapping(pIndex, mIndex, field, value) {
			providers[pIndex].mappings[mIndex][field] = value;
		}

		function submitProviders() {
			// Convert mappings array back to model_map object
			providers.forEach(p => {
				p.model_map = {};
				if (p.mappings) {
					p.mappings.forEach(m => {
						if (m.u && m.u.trim() !== "") {
							p.model_map[m.u.trim()] = m.b ? m.b.trim() : "";
						}
					});
				}
				// Clean up temporary field
				delete p.mappings;
			});
			
			document.getElementById('providers_json').value = JSON.stringify(providers);
			document.getElementById('providers-form').submit();
		}

		// Initial render
		renderProviders();
	</script>
</body>
</html>`
}

// htmlEscape escapes strings for safe embedding into HTML values.
func htmlEscape(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "\"", "&quot;")
	return s
}

func checked(b bool) string {
	if b {
		return "checked"
	}
	return ""
}

func main() {
	state, isNew := loadOrInitState()
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	log.Printf("Starting AI Proxy Server...")
	log.Printf("Listening on port: %s", port)
	log.Printf("Forwarding to: %s", state.getConfig().TargetURL)
	if isNew {
		log.Printf("Admin credentials generated. Username: %s Password: %s", state.creds.Username, state.creds.Password)
	}

	proxy := &ProxyHandler{state: state}

	// Admin routes
	http.HandleFunc("/admin/login", state.handleLogin)
	http.HandleFunc("/admin/logout", state.requireAuth(state.handleLogout))
	http.HandleFunc("/admin/save-settings", state.requireAuth(state.handleSaveSettings))
	http.HandleFunc("/admin/save-models", state.requireAuth(state.handleSaveModels))
	http.HandleFunc("/admin/save-providers", state.requireAuth(state.handleSaveProviders))
	http.HandleFunc("/admin/save-routes", state.requireAuth(state.handleSaveRoutes))
	http.HandleFunc("/admin", state.requireAuth(state.handleAdminPage))

	// API routes
	http.HandleFunc("/v1/chat/completions", proxy.ServeHTTP)
	http.HandleFunc("/api/chat", proxy.ServeOllamaChat)
	http.HandleFunc("/", proxy.ServeHTTP)

	err := http.ListenAndServe(":"+port, nil)
	if err != nil {
		log.Fatalf("Server failed to start: %v", err)
	}
}

// ProxyHandler handles the forwarding logic
type ProxyHandler struct {
	state *ServerState
}

// OllamaRequest represents the incoming Ollama request structure
type OllamaRequest struct {
	Model    string                 `json:"model"`
	Messages []interface{}          `json:"messages"`
	Stream   bool                   `json:"stream"`
	Options  map[string]interface{} `json:"options"`
}

// OpenAIRequest represents the outgoing OpenAI request structure
type OpenAIRequest struct {
	Model       string        `json:"model"`
	Messages    []interface{} `json:"messages"`
	Stream      bool          `json:"stream"`
	Temperature float64       `json:"temperature,omitempty"`
	TopP        float64       `json:"top_p,omitempty"`
	// Add other fields as needed, or use a map for dynamic fields
}

// ServeOllamaChat handles Ollama /api/chat requests and converts them to OpenAI format
func (p *ProxyHandler) ServeOllamaChat(w http.ResponseWriter, r *http.Request) {
	log.Printf("Received Ollama request from %s %s", r.RemoteAddr, r.Method)

	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// 1. Parse Ollama Request into a generic map to capture all fields
	var rawReq map[string]interface{}
	bodyBytes, _ := io.ReadAll(r.Body)
	r.Body.Close()

	if err := json.Unmarshal(bodyBytes, &rawReq); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	requestedModel, _ := rawReq["model"].(string)
	
	// Resolve provider and model mapping
	targetURL, apiKey, mappedModel := p.state.resolveProvider(requestedModel)
	supportsThinking := supportsThinking(targetURL)

	// 2. Convert to OpenAI Request
	openAIReq := make(map[string]interface{})

	// Copy standard fields
	if mappedModel != "" {
		openAIReq["model"] = mappedModel
	}
	if v, ok := rawReq["messages"]; ok {
		openAIReq["messages"] = v
	}
	if v, ok := rawReq["stream"]; ok {
		openAIReq["stream"] = v
	}

	// Handle "options" - flatten them into top-level
	if opts, ok := rawReq["options"].(map[string]interface{}); ok {
		for k, v := range opts {
			openAIReq[k] = v
		}
	}

	// Handle "think" parameter transformation
	// Cherry Studio sends "think": true, but Volcengine expects "thinking": {"type": "enabled"}
	shouldThink := false
	if t, ok := rawReq["think"].(bool); ok && t {
		shouldThink = true
	} else if t, ok := openAIReq["think"].(bool); ok && t {
		// It might have been in options and flattened
		shouldThink = true
	}

	// Gemini (OpenAI compatible) rejects unknown fields; only add thinking when supported.
	if supportsThinking && shouldThink {
		openAIReq["thinking"] = map[string]string{"type": "enabled"}
	}
	delete(openAIReq, "think") // Remove the original parameter if present
	delete(openAIReq, "thinking_budget")

	// Handle other top-level fields that might be passed directly (like "thinking" if client sends it top-level)
	// We exclude known Ollama fields that shouldn't be forwarded or have already been handled
	excludedFields := map[string]bool{
		"model": true, "messages": true, "stream": true, "options": true, "format": true, "keep_alive": true, "think": true, "enable_thinking": true,
	}

	for k, v := range rawReq {
		if !excludedFields[k] {
			openAIReq[k] = v
		}
	}

	reqBody, err := json.Marshal(openAIReq)
	if err != nil {
		http.Error(w, "Error marshalling request", http.StatusInternalServerError)
		return
	}

	// 3. Create Upstream Request
	if targetURL == "" {
		http.Error(w, "未配置目标 API 地址", http.StatusInternalServerError)
		return
	}

	req, err := http.NewRequest(http.MethodPost, targetURL, bytes.NewReader(reqBody))
	if err != nil {
		http.Error(w, "Error creating upstream request", http.StatusInternalServerError)
		return
	}

	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	// 4. Send Request
	client := p.state.getHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("Error forwarding request: %v", err)
		http.Error(w, "Error forwarding request: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// If upstream error, pass it through
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
		return
	}

	// 5. Handle Response (Streaming)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Transfer-Encoding", "chunked")
	w.WriteHeader(http.StatusOK)

	flusher, ok := w.(http.Flusher)
	if !ok {
		log.Println("Streaming not supported")
		return
	}

	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				break
			}
			log.Printf("Error reading upstream: %v", err)
			break
		}

		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		if !strings.HasPrefix(line, "data: ") {
			continue
		}

		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			// Send final done message
			finalResp := map[string]interface{}{
				"model":       rawReq["model"],
				"created_at":  time.Now().Format(time.RFC3339),
				"done":        true,
				"done_reason": "stop",
				"message": map[string]string{
					"role":    "assistant",
					"content": "",
				},
			}
			json.NewEncoder(w).Encode(finalResp)
			flusher.Flush()
			break
		}

		// Parse OpenAI Chunk
		var openAIChunk struct {
			Choices []struct {
				Delta map[string]interface{} `json:"delta"`
			} `json:"choices"`
		}

		if err := json.Unmarshal([]byte(data), &openAIChunk); err != nil {
			continue
		}

		if len(openAIChunk.Choices) > 0 {
			delta := openAIChunk.Choices[0].Delta

			content, _ := delta["content"].(string)
			reasoningContent, _ := delta["reasoning_content"].(string)

			// Fallback for other possible reasoning fields
			if reasoningContent == "" {
				if r, ok := delta["reasoning"].(string); ok {
					reasoningContent = r
				} else if t, ok := delta["thinking"].(string); ok {
					reasoningContent = t
				}
			}

			ollamaResp := map[string]interface{}{
				"model":      requestedModel,
				"created_at": time.Now().Format(time.RFC3339),
				"message": map[string]string{
					"role":    "assistant",
					"content": content,
				},
				"done": false,
			}

			if reasoningContent != "" {
				if msg, ok := ollamaResp["message"].(map[string]string); ok {
					// Cherry Studio expects "thinking" field for chain of thought
					msg["thinking"] = reasoningContent
				}
			}

			json.NewEncoder(w).Encode(ollamaResp)
			flusher.Flush()
		}
	}
}

func (p *ProxyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Log the incoming request
	log.Printf("Received request from %s %s", r.RemoteAddr, r.Method)

	// Only allow POST method for chat completions usually, but we can be permissive
	if r.Method != http.MethodPost && r.Method != http.MethodOptions {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Handle CORS (Optional, but good for browser-based clients)
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		w.WriteHeader(http.StatusOK)
		return
	}

	cfg := p.state.getConfig()

	// 1. Read the request body
	body, err := io.ReadAll(r.Body)
	if err != nil {
		log.Printf("Error reading body: %v", err)
		http.Error(w, "Error reading request body", http.StatusInternalServerError)
		return
	}
	r.Body.Close()

	// Try to rewrite model field based on mapping
	isStreamRequest := strings.Contains(string(body), `"stream":true`) || strings.Contains(string(body), `"stream": true`)
	var payload map[string]interface{}
	
	// Default to global config
	targetURL := cfg.TargetURL
	apiKey := cfg.APIKey
	supportsThink := supportsThinking(targetURL)

	if err := json.Unmarshal(body, &payload); err == nil {
		if modelVal, ok := payload["model"].(string); ok {
			// Resolve provider using original model name
			var mappedModel string
			targetURL, apiKey, mappedModel = p.state.resolveProvider(modelVal)
			supportsThink = supportsThinking(targetURL)
			payload["model"] = mappedModel
		}

		// Handle "enable_thinking" or "think" parameter transformation for Volcengine/DeepSeek
		shouldThink := false
		
		// Check and remove enable_thinking
		if val, ok := payload["enable_thinking"]; ok {
			if t, isBool := val.(bool); isBool && t {
				shouldThink = true
			}
			delete(payload, "enable_thinking")
		}
		
		// Check and remove think
		if val, ok := payload["think"]; ok {
			if t, isBool := val.(bool); isBool && t {
				shouldThink = true
			}
			delete(payload, "think")
		}

		// Remove thinking_budget for providers that don't support it (Gemini), keep otherwise
		if _, ok := payload["thinking_budget"]; ok {
			if !supportsThink {
				delete(payload, "thinking_budget")
			}
		}

		if shouldThink && supportsThink {
			payload["thinking"] = map[string]string{"type": "enabled"}
		} else {
			// Ensure no stray thinking field is sent to strict providers
			delete(payload, "thinking")
		}

		if updated, err := json.Marshal(payload); err == nil {
			body = updated
			// recompute stream flag because whitespace may change
			isStreamRequest = strings.Contains(string(body), `"stream":true`) || strings.Contains(string(body), `"stream": true`)
		}
	}

	if targetURL == "" {
		http.Error(w, "未配置目标 API 地址", http.StatusInternalServerError)
		return
	}

	// Check if this is a Gemini Native request (based on URL pattern)
	// If so, use the specialized handler that supports thinking
	if strings.Contains(targetURL, "generateContent") {
		p.ServeGeminiChat(w, r, targetURL, apiKey, payload)
		return
	}

	// 2. Create the upstream request to the Target API
	// We create a new request with the same body
	req, err := http.NewRequest(r.Method, targetURL, bytes.NewReader(body))
	if err != nil {
		log.Printf("Error creating upstream request: %v", err)
		http.Error(w, "Error creating upstream request", http.StatusInternalServerError)
		return
	}

	// 3. Copy headers from the original request
	// We copy Content-Type and other relevant headers.
	for k, v := range r.Header {
		// Skip some hop-by-hop headers if necessary, but usually copying is fine for this simple proxy
		req.Header[k] = v
	}

	// 4. Set the Authorization header
	// If an API Key is configured in env, override the user's key.
	// If not, we pass through the user's key (if they sent one).
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	// 5. Send the request to the upstream API
	client := p.state.getHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("Error forwarding request: %v", err)
		http.Error(w, "Error forwarding request: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	// 6. Copy response headers to the client
	// We remove hop-by-hop headers and Content-Length to ensure proper chunking
	for k, v := range resp.Header {
		// Skip hop-by-hop headers (Connection, Keep-Alive, etc.)
		// and Content-Length (let net/http handle chunking)
		if isHopByHop(k) || k == "Content-Length" {
			continue
		}
		w.Header()[k] = v
	}

	// Ensure SSE headers are set correctly if the upstream is sending a stream
	// This helps clients identify the response as a stream
	contentType := resp.Header.Get("Content-Type")
	if isStreamRequest && resp.StatusCode == http.StatusOK {
		// Force SSE headers if the client asked for stream and request was successful
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
	} else if strings.Contains(contentType, "text/event-stream") {
		// Fallback: if upstream says it's a stream
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
	}

	// Set CORS headers for the response as well
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "*")
	w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")

	// Write the status code
	w.WriteHeader(resp.StatusCode)

	// 7. Stream the response body back to the client
	// This supports both normal JSON responses and SSE (Server-Sent Events) for streaming.
	flusher, ok := w.(http.Flusher)

	buf := make([]byte, 4096) // 4KB buffer
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			_, writeErr := w.Write(buf[:n])
			if writeErr != nil {
				log.Printf("Error writing to client: %v", writeErr)
				break
			}
			// Flush immediately to support streaming
			if ok {
				flusher.Flush()
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			log.Printf("Error reading from upstream: %v", err)
			break
		}
	}
}

// isHopByHop checks if a header is a hop-by-hop header
func isHopByHop(header string) bool {
	hopHeaders := []string{
		"Connection",
		"Keep-Alive",
		"Proxy-Authenticate",
		"Proxy-Authorization",
		"Te",
		"Trailers",
		"Transfer-Encoding",
		"Upgrade",
	}
	for _, h := range hopHeaders {
		if http.CanonicalHeaderKey(h) == http.CanonicalHeaderKey(header) {
			return true
		}
	}
	return false
}

// ServeGeminiChat handles requests to Gemini Native API using the genai SDK.
// It converts OpenAI-formatted requests to Gemini format, enables thinking if requested,
// and streams the response back in OpenAI SSE format.
func (p *ProxyHandler) ServeGeminiChat(w http.ResponseWriter, r *http.Request, targetURL, apiKey string, payload map[string]interface{}) {
	ctx := r.Context()

	// 1. Initialize Gemini Client
	// We use the API Key. The targetURL is used to extract the model name,
	// but the SDK handles the endpoint.
	// Note: If the user has a custom base URL, genai.ClientConfig might need adjustment,
	// but here we assume standard Google API.
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		APIKey: apiKey,
	})
	if err != nil {
		log.Printf("Failed to create Gemini client: %v", err)
		http.Error(w, "Failed to create Gemini client", http.StatusInternalServerError)
		return
	}

	// 2. Extract Model Name from Target URL or Payload
	// Target URL format: .../models/{model}:generateContent
	// We can extract {model} from the URL.
	model := ""
	if strings.Contains(targetURL, "/models/") {
		parts := strings.Split(targetURL, "/models/")
		if len(parts) > 1 {
			sub := parts[1]
			if idx := strings.Index(sub, ":"); idx != -1 {
				model = sub[:idx]
			} else {
				model = sub
			}
		}
	}
	if model == "" {
		// Fallback to payload model if URL parsing fails
		if m, ok := payload["model"].(string); ok {
			model = m
		}
	}

	// 3. Convert OpenAI Messages to Gemini Contents
	var contents []*genai.Content
	if msgs, ok := payload["messages"].([]interface{}); ok {
		for _, m := range msgs {
			msgMap, ok := m.(map[string]interface{})
			if !ok {
				continue
			}
			role, _ := msgMap["role"].(string)
			contentStr, _ := msgMap["content"].(string)

			// Map roles: user->user, assistant->model, system->system (if supported) or user
			gRole := "user"
			if role == "assistant" {
				gRole = "model"
			} else if role == "system" {
				// Gemini supports system instructions separately, but for simplicity we might treat as user or model?
				// Actually, GenerateContentConfig has SystemInstruction.
				// For now, let's map system to user or handle it if we want to be precise.
				// Simple mapping:
				gRole = "user" 
			}

			contents = append(contents, &genai.Content{
				Role:  gRole,
				Parts: []*genai.Part{{Text: contentStr}},
			})
		}
	}

	// 4. Configure Generation
	config := &genai.GenerateContentConfig{}
	
	// Handle Thinking
	// We check if "thinking" field was added to payload (by our previous logic) OR if original request had it.
	// Our previous logic in ServeHTTP adds payload["thinking"] = {"type": "enabled"} if shouldThink is true.
	shouldThink := false
	if _, ok := payload["thinking"]; ok {
		shouldThink = true
	}
	
	if shouldThink {
		config.ThinkingConfig = &genai.ThinkingConfig{
			IncludeThoughts: true,
		}
	}

	// Map other parameters
	if t, ok := payload["temperature"].(float64); ok {
		val := float32(t)
		config.Temperature = &val
	}
	if t, ok := payload["top_p"].(float64); ok {
		val := float32(t)
		config.TopP = &val
	}
	// Add max_tokens etc if needed

	// 5. Call Gemini API (Streaming)
	respIterator := client.Models.GenerateContentStream(ctx, model, contents, config)

	// 6. Stream Response back in OpenAI SSE format
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}

	for resp, err := range respIterator {
		if err != nil {
			log.Printf("Gemini stream error: %v", err)
			// Try to send error as JSON chunk if possible, or just break
			break
		}

		for _, cand := range resp.Candidates {
			for _, part := range cand.Content.Parts {
				// Determine if this is thought or text
				// The SDK has part.Thought (bool) and part.Text (string)
				
				var content, reasoning string
				if part.Thought {
					reasoning = part.Text
				} else {
					content = part.Text
				}

				if content == "" && reasoning == "" {
					continue
				}

				// Construct OpenAI Chunk
				chunk := map[string]interface{}{
					"id":      "chatcmpl-" + randomString(10),
					"object":  "chat.completion.chunk",
					"created": time.Now().Unix(),
					"model":   model,
					"choices": []map[string]interface{}{
						{
							"index": 0,
							"delta": map[string]interface{}{
								"role": "assistant",
							},
							"finish_reason": nil,
						},
					},
				}
				
				delta := chunk["choices"].([]map[string]interface{})[0]["delta"].(map[string]interface{})
				if content != "" {
					delta["content"] = content
				}
				if reasoning != "" {
					// Cherry Studio expects "thinking" or "reasoning_content"
					// We use "thinking" as per user request/screenshot context
					delta["thinking"] = reasoning
					delta["reasoning_content"] = reasoning // For compatibility
				}

				data, _ := json.Marshal(chunk)
				fmt.Fprintf(w, "data: %s\n\n", data)
				flusher.Flush()
			}
		}
	}

	// Send [DONE]
	fmt.Fprintf(w, "data: [DONE]\n\n")
	flusher.Flush()
}
