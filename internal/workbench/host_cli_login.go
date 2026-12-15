package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/diagnostics"
)

type hostCLIFocus struct {
	ID      string `json:"id"`
	Tab     string `json:"tab,omitempty"`
	Desktop string `json:"desktop_instance_id,omitempty"`
	until   time.Time
}

func (s *Server) requestCLIBrowser(focus hostCLIFocus) {
	s.mu.Lock()
	focus.ID, focus.until = randomToken()[:16], time.Now().Add(5*time.Minute)
	s.hostCLIBrowser = focus
	s.mu.Unlock()
}

func (s *Server) hostCLILogin(ctx context.Context, c *hostCLIConn, rawLoginMethod string) error {
	loginMethod, err := normalizeLoginMethod(rawLoginMethod)
	if err != nil {
		diagnostics.Log("warn", "host-cli", "host cli login rejected invalid login_method")
		return err
	}
	diagnostics.Log("info", "host-cli", fmt.Sprintf("host cli login requested login_mode=%s", diagAuthMode(loginMethod)))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _, _, _ = c.ReadMessage(); cancel() }()
	var selection claudeSelection
	var selectErr error
	var loginID string
	if loginMethod == "console" {
		// Explicit `cage login --console` targets a Console account; an
		// existing claude.ai subscription stays separate and must not satisfy
		// or be overwritten by this Console login.
		pin, pinErr := s.cliPinnedAccount()
		if pinErr != nil {
			return pinErr
		}
		list, listErr := s.cliAccountRoster()
		if listErr != nil {
			return listErr
		}
		if pin != "" {
			if a := list.find(pin); a != nil && a.isConsole() {
				if a.Source == "managed" {
					loginID = a.ID
				}
				selection, selectErr = list.explicitCodeAccount(a.ID)
			} else {
				selectErr = errNoClaudeAllocation
			}
		} else {
			selectErr = errNoClaudeAllocation
			for _, a := range list.Accounts {
				if a.isConsole() && a.Status == "ready" && !a.CodeUnlinked {
					if a.Source == "managed" {
						loginID = a.ID
					}
					selection, selectErr = list.explicitCodeAccount(a.ID)
					break
				}
			}
		}
	} else {
		selection, selectErr = s.cliDefaultAccount(ctx, "")
	}
	if errors.Is(selectErr, errClaudeNeedsLogin) && loginMethod != "console" {
		id, err := s.cliPinnedAccount()
		if err != nil {
			return err
		}
		list, err := s.cliAccountRoster()
		if err != nil {
			return err
		}
		a := list.find(id)
		if a == nil {
			return errors.New("CLI 所选账号已移除，请用 cage account use auto 恢复自动分配")
		}
		if a.Source == "managed" {
			loginID = a.ID
		}
		if a.isConsole() {
			loginMethod = "console"
		}
	} else if selectErr != nil && !errors.Is(selectErr, errNoClaudeAllocation) && !errors.Is(selectErr, errClaudeNeedsLogin) {
		return selectErr
	}
	if errors.Is(selectErr, errNoClaudeAllocation) {
		// The desktop can have observed a valid default login without the
		// user enrolling it in scheduling. Explicit login may claim it when
		// its auth method matches the requested login mode.
		reading, err := s.probeClaude(ctx, "default")
		if err != nil {
			return err
		}
		if reading.subject() != "" && (loginMethod == "" || normalizeClaudeAuthMethod(reading.AuthMethod) == loginMethod) {
			selection, selectErr = s.verifiedCodeAccount(ctx, "default", "")
			if selectErr != nil {
				return selectErr
			}
			if selection.ID != "" {
				if err = s.bindCLILogin(ctx, selection.Subject); err != nil {
					return err
				}
			}
		}
	}
	if selectErr == nil {
		if selection.ID != "" && selection.GuestID != "default" {
			loginID = selection.ID
		}
		guest := selection.GuestID
		if guest == "" {
			guest = "default"
		}
		reading, err := s.probeCodeLogin(ctx, guest, selection.ID)
		if err != nil {
			return err
		}
		if reading.subject() != "" && (selection.Subject == "" || selection.Subject == reading.subject()) {
			if selection.ID == "" {
				selection, err = s.verifiedCodeAccount(ctx, "default", "")
				if err != nil {
					return err
				}
				if selection.ID != "" {
					if err = s.bindCLILogin(ctx, selection.Subject); err != nil {
						return err
					}
				}
			}
			s.mu.Lock()
			token := s.credentials.Token
			s.mu.Unlock()
			page := "https://claude.ai"
			targetSite := "claudeai"
			if normalizeClaudeAuthMethod(reading.AuthMethod) == "console" {
				page = "https://platform.claude.com"
				targetSite = "console"
			}
			diagnostics.Log("info", "host-cli", fmt.Sprintf(
				"host cli login reused account8=%s login_mode=%s target_site=%s subj8=%s",
				diagShortID(selection.ID), diagAuthMode(reading.AuthMethod), targetSite, diagShortID(reading.subject()),
			))
			data := map[string]string{"url": page}
			if !s.op.TryLock() {
				return errTerminalBusy
			}
			defer s.op.Unlock()
			if selection.ID != "" {
				a, err := s.accountForRoute(selection.ID)
				if err != nil {
					return err
				}
				if a.BrowserProfile {
					if err = s.openAccountBrowserPage(ctx, a, page); err != nil {
						return err
					}
					s.requestCLIBrowser(hostCLIFocus{Desktop: a.DesktopInstanceID})
					return c.event(hostCLIEvent{Type: "exit", Message: "Claude 账号已登录，可使用 Claude Code。"})
				}
				if a.ProxyNodeID != "" {
					if err = s.ensureAccountNetwork(ctx, a.ID, a.ProxyNodeID); err != nil {
						return err
					}
					data["route"] = a.ID
				}
				data["account"] = a.ID
			}
			body, _ := json.Marshal(data)
			reply, err := s.guestAPI(ctx, token, "POST", "/new", body)
			if err != nil {
				return err
			}
			var tab struct{ ID string }
			if json.Unmarshal(reply, &tab) != nil || tab.ID == "" {
				return errors.New("Cage 浏览器未能打开 Claude 页面")
			}
			s.requestCLIBrowser(hostCLIFocus{Tab: tab.ID})
			return c.event(hostCLIEvent{Type: "exit", Message: "Claude 账号已登录，可使用 Claude Code。"})
		}
	}
	diagnostics.Log("info", "host-cli", fmt.Sprintf(
		"host cli login spawning terminal account8=%s login_mode=%s",
		diagShortID(loginID), diagAuthMode(loginMethod),
	))
	t, err := s.createTerminal(terminalRequest{Kind: "claude-login", ClaudeAccountID: loginID, LoginMethod: loginMethod, BackgroundLogin: true, requestContext: ctx})
	if err != nil {
		return err
	}
	focus := hostCLIFocus{}
	if loginID != "" {
		a, err := s.accountForRoute(loginID)
		if err != nil {
			return err
		}
		if a.BrowserProfile {
			focus.Desktop = a.DesktopInstanceID
		}
	}
	s.requestCLIBrowser(focus)
	if err := c.event(hostCLIEvent{Type: "notice", Message: "请在 Cage 浏览器中完成 Claude 账号授权。"}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.done:
	}
	t.mu.Lock()
	success, guest, account := t.exitOK && !t.dismissed, t.loginGuestID, t.claudeAccountID
	t.mu.Unlock()
	if !success {
		return errors.New("Claude 账号授权未完成")
	}
	reading, err := s.probeCodeLogin(ctx, guest, account)
	if err != nil {
		return err
	}
	if reading.subject() == "" {
		return errors.New("Claude Code 尚未确认登录")
	}
	if err = s.confirmClaudeLogin(ctx, account); err != nil {
		return err
	}
	if err = s.bindCLILogin(ctx, reading.subject()); err != nil {
		return err
	}
	diagnostics.Log("info", "host-cli", fmt.Sprintf(
		"host cli login completed account8=%s login_mode=%s subj8=%s",
		diagShortID(account), diagAuthMode(reading.AuthMethod), diagShortID(reading.subject()),
	))
	return c.event(hostCLIEvent{Type: "exit", Message: "Claude 账号已登录，可使用 Claude Code。"})
}
