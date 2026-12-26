package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"strings"
	"time"

	"github.com/loorisr/logalert/internal/config"
)

// RunOliveTin starts an OliveTin action, waits for its end and describes the
// result.
func (s *Sender) RunOliveTin(ctx context.Context, set config.Settings, action config.OliveTinAction) (title, body string, err error) {
	title, body = "Olivetin Action Failed", "Olivetin Action failed with no response"
	base := strings.TrimRight(config.Val(set.OliveTinURL), "/")
	h := http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}}

	if user, pass := config.Val(set.OliveTinUsername), config.Val(set.OliveTinPassword); user != "" && pass != "" {
		login, _ := json.Marshal(map[string]string{"username": user, "password": pass})
		_, answer, err := s.request(ctx, http.MethodPost, base+"/api/LocalUserLogin", string(login), h, 30*time.Second)
		if err != nil {
			return title, "Olivetin login failed", fmt.Errorf("login: %w", err)
		}
		for _, c := range (&http.Response{Header: answer}).Cookies() {
			if c.Name == "olivetin-sid-local" {
				h.Set("Cookie", c.Name+"="+c.Value)
			}
		}
		if h.Get("Cookie") == "" {
			return title, "Olivetin login failed", fmt.Errorf("login: no session cookie received")
		}
	}

	request := map[string]any{"actionId": action.ID}
	if len(action.Arguments) > 0 {
		request["arguments"] = action.Arguments
	}
	payload, _ := json.Marshal(request)
	answer, _, err := s.request(ctx, http.MethodPost, base+"/api/StartActionAndWait", string(payload), h, 10*time.Minute)
	if err != nil {
		return title, body, err
	}
	var result struct {
		LogEntry struct {
			Title    string `json:"actionTitle"`
			Icon     string `json:"actionIcon"`
			Output   string `json:"output"`
			Started  bool   `json:"executionStarted"`
			Finished bool   `json:"executionFinished"`
			Blocked  bool   `json:"blocked"`
			ExitCode int    `json:"exitCode"`
		} `json:"logEntry"`
	}
	if err := json.Unmarshal([]byte(answer), &result); err != nil {
		return title, body, fmt.Errorf("invalid answer: %w", err)
	}
	e := result.LogEntry
	if e.Title == "" {
		e.Title = "unknown action"
	}
	name := strings.TrimSpace(html.UnescapeString(e.Icon) + " " + e.Title)
	body = "Output:\n" + e.Output
	if e.Started && e.Finished && !e.Blocked && e.ExitCode == 0 {
		return fmt.Sprintf("Olivetin Action '%s' was run successfully", name), body, nil
	}
	return fmt.Sprintf("Olivetin action '%s' failed", name), body, nil
}
