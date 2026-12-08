package api

import (
	"encoding/json"
	stdlog "log"
	"path/filepath"
	"sort"
	"strings"

	"github.com/danieliser/agentruntime/pkg/credentials"
	"github.com/danieliser/agentruntime/pkg/mediaredact"
	"github.com/danieliser/agentruntime/pkg/session"
)

// diagnosticLog configures one session's diagnostic NDJSON mirror and the
// media redaction of the provider transcripts AgentD keeps for it.
type diagnosticLog struct {
	redactions   []string
	persistMedia bool
	dataDir      string
	discard      bool
}

// redactProviderHomes replaces media in the provider homes AgentD made for a
// session ({dataDir}/claude-sessions/<id>, {dataDir}/codex-sessions/<id>)
// once its provider process has exited. Transcripts keep provider-valid text
// placeholders so the session can still be resumed; media files are removed.
func (log diagnosticLog) redactProviderHomes(sessionID string) {
	if log.persistMedia || log.dataDir == "" {
		return
	}
	for _, home := range providerHomeDirs(log.dataDir, sessionID) {
		report, err := mediaredact.RedactTree(home, mediaredact.ModeTranscript, true)
		if err != nil {
			stdlog.Printf("[session %s] warning: provider transcript media redaction failed: %v", sessionID, err)
			continue
		}
		if report.Payloads > 0 || report.FilesRemoved > 0 {
			stdlog.Printf("[session %s] redacted %d media payloads and removed %d media files from %s", sessionID, report.Payloads, report.FilesRemoved, filepath.Base(filepath.Dir(home)))
		}
	}
}

// providerHomeDirs lists the per-session provider homes AgentD creates. The
// session ID must be one path element.
func providerHomeDirs(dataDir, sessionID string) []string {
	if !safeSessionPathElement(sessionID) {
		return nil
	}
	return []string{
		filepath.Join(dataDir, "claude-sessions", sessionID),
		filepath.Join(dataDir, "codex-sessions", sessionID),
	}
}

func safeSessionPathElement(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, char := range id {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') || char == '-' || char == '_' {
			continue
		}
		return false
	}
	return true
}

func (log diagnosticLog) options(sessionID string) []session.LogWriterOption {
	options := []session.LogWriterOption{
		session.WithDiagnosticRedactions(log.redactions...),
		session.WithPersistMedia(log.persistMedia),
	}
	switch {
	case log.persistMedia && log.discard:
		options = append(options, session.WithMediaTransform(func(raw []byte) ([]byte, error) {
			out, _ := mediaredact.Discarded(raw)
			return out, nil
		}))
	case log.persistMedia && log.dataDir != "":
		options = append(options, session.WithMediaTransform(func(raw []byte) ([]byte, error) {
			out, err := mediaredact.Externalize(raw, log.dataDir, sessionID)
			if err != nil {
				stdlog.Printf("[session %s] diagnostic media storage failed: %v", sessionID, err)
			}
			return out, err
		}))
	}
	return options
}

// diagnosticLog returns the mirror settings for a session request.
func (s *Server) diagnosticLog(request SessionRequest) diagnosticLog {
	return diagnosticLog{redactions: s.sessionDiagnosticRedactions(request), persistMedia: s.persistMedia, dataDir: s.dataDir, discard: request.DiscardMedia}
}

// sessionDiagnosticRedactions adds daemon-supplied provider secrets, which are
// never part of the request, to the request-owned redactions.
func (s *Server) sessionDiagnosticRedactions(request SessionRequest) []string {
	values := diagnosticRedactions(request)
	token, err := credentials.ReadClaudeOAuthToken(s.dataDir)
	if err != nil || token == "" {
		return values
	}
	values = append(values, token)
	sort.Strings(values)
	return values
}

// diagnosticRedactions returns request-owned values that must never appear in
// the best-effort diagnostic mirror. It does not affect canonical events,
// replay bytes, results, or receipts.
func diagnosticRedactions(request SessionRequest) []string {
	values := make(map[string]struct{})
	add := func(value string) {
		if value != "" {
			values[value] = struct{}{}
		}
	}
	add(request.Prompt)
	for _, line := range strings.Split(request.Prompt, "\n") {
		add(strings.TrimSpace(line))
	}
	grants := make(map[string]struct{}, len(request.SecretGrants))
	for _, name := range request.SecretGrants {
		grants[name] = struct{}{}
	}
	for name, value := range request.Env {
		_, granted := grants[name]
		if !granted && !diagnosticSensitiveEnvName(name) {
			continue
		}
		add(value)
		var decoded any
		if json.Unmarshal([]byte(value), &decoded) == nil {
			collectDiagnosticJSONStrings(decoded, add)
		}
	}
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func diagnosticSensitiveEnvName(name string) bool {
	upper := strings.ToUpper(name)
	for _, marker := range []string{"TOKEN", "SECRET", "PASSWORD", "AUTH", "COOKIE", "CREDENTIAL", "API_KEY", "ACCESS_KEY", "PRIVATE_KEY"} {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return false
}

func collectDiagnosticJSONStrings(value any, add func(string)) {
	switch typed := value.(type) {
	case string:
		add(typed)
	case []any:
		for _, item := range typed {
			collectDiagnosticJSONStrings(item, add)
		}
	case map[string]any:
		for _, item := range typed {
			collectDiagnosticJSONStrings(item, add)
		}
	}
}
