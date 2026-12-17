package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/store"
)

func TestDBTemplateRequestGuards(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	source, restore := t.TempDir(), t.TempDir()
	s := &Server{db: db, agentCfg: agent.Config{
		AllowedSources: []string{source}, AllowedRestores: []string{restore},
		StateDir: filepath.Join(source, "state"), WorkDir: filepath.Join(restore, "work"),
	}}
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		request map[string]string
		status  int
	}{
		{"export binary", s.handleDBTemplateExport, map[string]string{"binaryOverride": "unused"}, 400},
		{"verify binary", s.handleDBTemplateVerify, map[string]string{"binaryOverride": "unused"}, 400},
		{"custom SQL", s.handleDBTemplateVerify, map[string]string{"healthQuery": "SELECT 1"}, 400},
		{"write to source", s.handleDBTemplateExport, map[string]string{"outputFile": filepath.Join(source, "out")}, 403},
		{"read from restore", s.handleDBTemplateVerify, map[string]string{"dumpFile": filepath.Join(restore, "input")}, 403},
		{"write to work", s.handleDBTemplateExport, map[string]string{"outputFile": filepath.Join(s.agentCfg.WorkDir, "out")}, 403},
		{"read from state", s.handleDBTemplateVerify, map[string]string{"dumpFile": filepath.Join(s.agentCfg.StateDir, "input")}, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(tc.request)
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			tc.handler(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
			if w.Code != tc.status {
				t.Fatalf("got %d %s, want %d", w.Code, w.Body, tc.status)
			}
		})
	}
}
