package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/diagnostics"
)

func TestClaudeConsoleAndSubscriptionCoexistAsSeparateAccounts(t *testing.T) {
	now := time.Now()
	subID := "111111111111111111111111"
	consoleID := "222222222222222222222222"
	const email = "alice@example.com"
	const org = "org-1234"

	list := claudeAccountList{
		Accounts: []claudeAccount{
			{ID: subID, Source: "managed", Label: email},
			{ID: consoleID, Source: "managed", Label: email},
		},
		Scheduling: (claudeScheduling{}).defaults(),
	}
	subSnap := claudeGuestSnapshot{LoggedIn: true, Email: email, Organization: org, Plan: "pro"}
	consoleSnap := claudeGuestSnapshot{LoggedIn: true, Email: email, Organization: org, AuthMethod: "console"}

	if subSnap.subject() == "" || consoleSnap.subject() == "" || subSnap.subject() == consoleSnap.subject() {
		t.Fatalf("expected distinct non-empty subjects for subscription and console: sub=%q console=%q", subSnap.subject(), consoleSnap.subject())
	}
	if err := list.observe(subID, subSnap, now); err != nil {
		t.Fatal(err)
	}
	if err := list.observe(consoleID, consoleSnap, now); err != nil {
		t.Fatal(err)
	}
	if list.Accounts[0].Status != "ready" || list.Accounts[1].Status != "ready" {
		t.Fatalf("same email+org subscription and console accounts must both be ready, got %+v", list.Accounts)
	}
	if list.Accounts[0].AuthMethod != "" || list.Accounts[1].AuthMethod != "console" {
		t.Fatalf("unexpected auth methods: %+v", list.Accounts)
	}
	if list.bySubject(subSnap.subject()) != &list.Accounts[0] || list.bySubject(consoleSnap.subject()) != &list.Accounts[1] {
		t.Fatalf("bySubject did not resolve subscription and console accounts independently")
	}
	if err := list.prepareCLIAccounts(); err != nil {
		t.Fatal(err)
	}
	if list.Accounts[0].Name != "alice" || list.Accounts[1].Name != "alice-console" {
		t.Fatalf("expected distinct suggested CLI names alice / alice-console, got %q / %q", list.Accounts[0].Name, list.Accounts[1].Name)
	}

	// Switching an existing subscription account to Console marks it as changed instead of silently overwriting.
	if err := list.observe(subID, consoleSnap, now); err != nil {
		t.Fatal(err)
	}
	if list.Accounts[0].Status != "changed" {
		t.Fatalf("switching subscription profile to console must mark status=changed, got %q", list.Accounts[0].Status)
	}

	// A second Console account with the same email+org is still rejected as duplicate.
	dupID := "333333333333333333333333"
	list.Accounts = append(list.Accounts, claudeAccount{ID: dupID, Source: "managed", Label: email})
	if err := list.observe(dupID, consoleSnap, now); err != nil {
		t.Fatal(err)
	}
	if list.find(dupID).Status != "duplicate" {
		t.Fatalf("duplicate console account must be marked duplicate, got %q", list.find(dupID).Status)
	}
}

func TestDesktopBindSeparatesSubscriptionAndConsoleForSameEmail(t *testing.T) {
	const email = "alice@example.com"
	const org = "11111111-2222-3333-4444-555555555555"
	subDesktop := "aaaaaaaaaaaaaaaaaaaaaaaa"
	consoleDesktop := "bbbbbbbbbbbbbbbbbbbbbbbb"

	list := claudeAccountList{
		PendingDesktop: subDesktop,
		Scheduling:     (claudeScheduling{}).defaults(),
	}
	changed, dest, _ := list.bindDesktop(subDesktop, claudeGuestSnapshot{LoggedIn: true, Email: email, Organization: org})
	if !changed || dest != subDesktop || len(list.Accounts) != 1 || list.Accounts[0].isConsole() {
		t.Fatalf("expected subscription desktop binding, got changed=%v dest=%q accounts=%+v", changed, dest, list.Accounts)
	}

	list.PendingDesktop = consoleDesktop
	changed, dest, _ = list.bindDesktop(consoleDesktop, claudeGuestSnapshot{LoggedIn: true, Email: email, Organization: org, AuthMethod: "console"})
	if !changed || dest != consoleDesktop || len(list.Accounts) != 2 {
		t.Fatalf("expected second independent account for console desktop, got changed=%v dest=%q accounts=%+v", changed, dest, list.Accounts)
	}
	if list.Accounts[0].DesktopInstanceID != subDesktop || list.Accounts[1].DesktopInstanceID != consoleDesktop {
		t.Fatalf("desktop instances collided: %+v", list.Accounts)
	}
	if !list.Accounts[1].isConsole() {
		t.Fatalf("expected second account to have auth_method=console: %+v", list.Accounts[1])
	}
	if entry := list.desktopEntry(consoleDesktop); entry.AuthMethod != "console" {
		t.Fatalf("desktopEntry missing auth_method=console: %+v", entry)
	}
	if entry := list.desktopEntry(subDesktop); entry.AuthMethod != "" {
		t.Fatalf("subscription desktopEntry should not carry console auth_method: %+v", entry)
	}
}

func TestManagedClaudeLoginScriptAndValidation(t *testing.T) {
	id := "111111111111111111111111"
	if got := managedClaudeLoginScript(id, ""); strings.Contains(got, "--console") {
		t.Fatalf("default login script should not pass --console: %q", got)
	}
	if got := managedClaudeLoginScript(id, "console"); !strings.HasSuffix(got, "login "+id+" --console") {
		t.Fatalf("console login script missing --console: %q", got)
	}
	if m, err := normalizeLoginMethod("console"); err != nil || m != "console" {
		t.Fatalf("normalizeLoginMethod(console) = %q, %v", m, err)
	}
	if m, err := normalizeLoginMethod("claudeai"); err != nil || m != "" {
		t.Fatalf("normalizeLoginMethod(claudeai) = %q, %v", m, err)
	}
	if _, err := normalizeLoginMethod("invalid"); err == nil {
		t.Fatal("expected error for invalid login_method")
	}
}

func TestConsoleAccountSkippedByAutomaticPanelUsageProbe(t *testing.T) {
	s := testServer(t)
	s.mu.Lock()
	s.ready = true
	s.mu.Unlock()
	probed := make(chan string, 4)
	s.claudeAccounts.usageProbe = func(_ context.Context, guest, _ string) (claudeGuestSnapshot, error) {
		probed <- guest
		return claudeGuestSnapshot{LoggedIn: true, Email: "sub@example.com", UsageStatus: "reported"}, nil
	}
	list := claudeAccountList{
		Accounts: []claudeAccount{
			{ID: "111111111111111111111111", Source: "managed", Label: "sub@example.com", Email: "sub@example.com", Status: "ready", Enabled: true},
			{ID: "222222222222222222222222", Source: "managed", Label: "sub@example.com", Email: "sub@example.com", AuthMethod: "console", Status: "ready", Enabled: true},
		},
		Scheduling: (claudeScheduling{}).defaults(),
	}
	if err := s.saveClaudeAccounts(list); err != nil {
		t.Fatal(err)
	}
	s.startClaudePanelUsage(list)
	select {
	case got := <-probed:
		if got != "111111111111111111111111" {
			t.Fatalf("expected only subscription account to be auto-probed, got %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for subscription usage probe")
	}
	select {
	case extra := <-probed:
		t.Fatalf("console account must not be auto-probed by usage panel, got %q", extra)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestTerminalCreateRejectsInvalidLoginMethod(t *testing.T) {
	s := testServer(t)
	w := request(s, http.MethodPost, "/api/terminals", s.origin, `{"kind":"claude-login","login_method":"bogus"}`, true)
	if w.Code == http.StatusOK {
		t.Fatalf("expected non-200 for invalid login_method, got %d body=%q", w.Code, w.Body.String())
	}

	w2 := request(s, http.MethodPost, "/api/terminals", s.origin, `{"kind":"shell","login_method":"console"}`, true)
	if w2.Code == http.StatusOK {
		t.Fatalf("expected non-200 for login_method on shell terminal, got %d body=%q", w2.Code, w2.Body.String())
	}
}

func TestLoadClaudeAccountsPersistsConsoleAuthMethod(t *testing.T) {
	s := testServer(t)
	list := claudeAccountList{
		Accounts: []claudeAccount{
			{ID: "111111111111111111111111", Source: "managed", Label: "alice@example.com", Email: "alice@example.com", Status: "ready"},
			{ID: "222222222222222222222222", Source: "managed", Label: "alice@example.com", Email: "alice@example.com", AuthMethod: "console", Status: "ready"},
		},
		Scheduling: (claudeScheduling{}).defaults(),
	}
	if err := s.saveClaudeAccounts(list); err != nil {
		t.Fatal(err)
	}
	reloaded, err := s.loadClaudeAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Accounts) != 2 || reloaded.Accounts[0].isConsole() || !reloaded.Accounts[1].isConsole() {
		raw, _ := json.Marshal(reloaded.Accounts)
		t.Fatalf("unexpected reloaded accounts: %s", raw)
	}
}

func TestHostCLILoginConsoleOpensPlatformAndShowsDualAccountsInList(t *testing.T) {
	s := agentTestController(t)
	s.ready = true
	subID := "111111111111111111111111"
	consoleID := "222222222222222222222222"
	const email = "alice@example.com"
	const org = "org-dual"
	if err := s.saveClaudeAccounts(claudeAccountList{
		Accounts: []claudeAccount{
			{ID: subID, Source: "managed", Label: email, Email: email, Organization: org, Status: "ready", Enabled: true},
			{ID: consoleID, Source: "managed", Label: email, Email: email, Organization: org, AuthMethod: "console", Status: "ready", Enabled: true},
		},
		Scheduling: (claudeScheduling{}).defaults(),
	}); err != nil {
		t.Fatal(err)
	}
	s.claudeAccounts.probe = func(_ context.Context, guest string) (claudeGuestSnapshot, error) {
		if guest == consoleID {
			return claudeGuestSnapshot{LoggedIn: true, Email: email, Organization: org, AuthMethod: "console"}, nil
		}
		return claudeGuestSnapshot{LoggedIn: true, Email: email, Organization: org, Plan: "pro"}, nil
	}
	type openTab struct{ URL, Account string }
	requested := make(chan openTab, 2)
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var opened openTab
		if r.URL.Path != "/new" || r.Method != "POST" || json.NewDecoder(r.Body).Decode(&opened) != nil {
			http.Error(w, "invalid guest browser request", 400)
			return
		}
		requested <- opened
		_, _ = w.Write([]byte(`{"id":"console-browser-tab"}`))
	}))
	defer guest.Close()
	s.browserControl = localBrowserClient(t, s.lifetimeContext(), guest)
	defer s.browserControl.close()

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	client, err := agentConnect(ctx, s.configPath)
	if err != nil {
		t.Fatal(err)
	}
	defer client.close()

	var out, stderr bytes.Buffer
	code, err := cliExchange(ctx, client, hostCLIRequest{Action: "login", LoginMethod: "console"}, strings.NewReader(""), &out, &stderr, nil)
	if err != nil || code != 0 {
		t.Fatalf("console login: %v (%d) %s", err, code, stderr.String())
	}
	opened := <-requested
	if opened.URL != "https://platform.claude.com" || opened.Account != consoleID {
		t.Fatalf("expected console login to open platform.claude.com for console account, got %+v", opened)
	}

	out.Reset()
	stderr.Reset()
	code, err = cliExchange(ctx, client, hostCLIRequest{Action: "accounts"}, strings.NewReader(""), &out, &stderr, nil)
	if err != nil || code != 0 {
		t.Fatalf("accounts list: %v (%d) %s", err, code, stderr.String())
	}
	got := out.String()
	for _, want := range []string{"TYPE", "claude.ai", "console", "alice", "alice-console"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in accounts table:\n%s", want, got)
		}
	}
}

func TestConsoleDiagnosticMessagesSurviveRedaction(t *testing.T) {
	messages := []string{
		"login terminal start account8=11111111 guest8=22222222 login_mode=console inherited=false background=true browser_profile=false",
		"desktop bind instance=default logged_in=true observed_mode=console subj8=abcdef12 dest=aaaaaaaa owner_num=2 owner8=22222222 owner_mode=console desktop_status=ready restart=false total_accounts=2 err=<nil>",
		"refresh account id8=22222222 guest8=22222222 finished=true logged_in=true login_mode=console subj8=abcdef12 outcome=created total_accounts=2 err=<nil>",
		"host cli login reused account8=22222222 login_mode=console target_site=console subj8=abcdef12",
	}
	for _, msg := range messages {
		redacted := diagnostics.Redact(msg)
		if redacted != msg {
			t.Fatalf("diagnostic message was unexpectedly altered by Redact:\n  in:  %s\n  out: %s", msg, redacted)
		}
	}
}

func TestDesktopSynthetic3PConsoleRecognitionAndCodeLinking(t *testing.T) {
	const org = "2f7450d9-70e7-4637-9b97-b539b2c4f610"
	const realEmail = "alice@example.com"

	// 1. Desktop 3p Console login (even if older guest omitted auth_method) creates a Console account
	//    and stays separate from a claude.ai subscription account in the same organization.
	s := testServer(t)
	list := claudeAccountList{
		Accounts: []claudeAccount{
			{ID: "111111111111111111111111", Source: "managed", Label: realEmail, Email: realEmail, Organization: org, Status: "ready", Enabled: true},
		},
		Scheduling: (claudeScheduling{}).defaults(),
	}
	changed, dest, _ := list.bindDesktop("default", claudeGuestSnapshot{
		LoggedIn:     true,
		Email:        "cowork-3p@localhost",
		Organization: org,
	})
	if !changed || dest != "default" || len(list.Accounts) != 2 {
		t.Fatalf("expected separate console account for cowork-3p@localhost, got changed=%v dest=%q accounts=%+v", changed, dest, list.Accounts)
	}
	consoleAcc := list.Accounts[1]
	if !consoleAcc.isConsole() || consoleAcc.Label != "Claude Console (2f7450d9)" || consoleAcc.DesktopInstanceID != "default" {
		t.Fatalf("unexpected desktop console account: %+v", consoleAcc)
	}
	if err := list.prepareCLIAccounts(); err != nil {
		t.Fatal(err)
	}
	if list.Accounts[1].Name != "console" {
		t.Fatalf("expected suggested CLI name 'console' for synthetic desktop console account, got %q", list.Accounts[1].Name)
	}

	// 2. Authorizing Claude Code with Console in the same organization upgrades the synthetic
	//    Desktop Console account in-place (preserving Desktop binding, never touching subscription).
	guestCodeID := "333333333333333333333333"
	sel, err := s.archiveCodeReading(context.Background(), &list, guestCodeID, claudeGuestSnapshot{
		LoggedIn:     true,
		Email:        realEmail,
		Organization: org,
		AuthMethod:   "console",
	})
	if err != nil {
		t.Fatalf("archiveCodeReading failed: %v", err)
	}
	if sel.ID != consoleAcc.ID || len(list.Accounts) != 2 {
		t.Fatalf("expected console code login to upgrade desktop console account %s, got sel=%+v accounts=%+v", consoleAcc.ID, sel, list.Accounts)
	}
	upgraded := list.find(consoleAcc.ID)
	if upgraded.Email != realEmail || upgraded.Label != realEmail || upgraded.CodeUnlinked || upgraded.Status != "ready" || upgraded.DesktopInstanceID != "default" || upgraded.DesktopStatus != "ready" || !upgraded.isConsole() {
		t.Fatalf("unexpected upgraded console account: %+v", upgraded)
	}
	if upgraded.Name != "alice-console" {
		t.Fatalf("expected upgraded CLI name 'alice-console', got %q", upgraded.Name)
	}

	// 3. Subsequent Desktop 3p observation continues matching the upgraded real-email Console account
	//    without creating duplicates or triggering identity_conflict.
	changed, dest, restart := list.bindDesktop("default", claudeGuestSnapshot{
		LoggedIn:     true,
		Email:        "cowork-3p@localhost",
		Organization: org,
		AuthMethod:   "console",
	})
	if changed || dest != "default" || restart || len(list.Accounts) != 2 {
		t.Fatalf("expected steady desktop binding after upgrade, got changed=%v dest=%q restart=%v count=%d", changed, dest, restart, len(list.Accounts))
	}
}

func TestDesktopSynthetic3PBindsToExistingTerminalConsoleAccount(t *testing.T) {
	const org = "2f7450d9-70e7-4637-9b97-b539b2c4f610"
	const realEmail = "alice@example.com"
	subID := "111111111111111111111111"
	consoleID := "222222222222222222222222"

	list := claudeAccountList{
		Accounts: []claudeAccount{
			{ID: subID, Source: "managed", Label: realEmail, Email: realEmail, Organization: org, Status: "ready", Enabled: true},
			{ID: consoleID, Source: "managed", Label: realEmail, Email: realEmail, Organization: org, AuthMethod: "console", Status: "ready", Enabled: true},
		},
		Scheduling: (claudeScheduling{}).defaults(),
	}
	changed, dest, _ := list.bindDesktop("default", claudeGuestSnapshot{
		LoggedIn:     true,
		Email:        "cowork-3p@localhost",
		Organization: org,
		AuthMethod:   "console",
	})
	if !changed || dest != "default" || len(list.Accounts) != 2 {
		t.Fatalf("expected desktop 3p console to bind existing console account, got changed=%v dest=%q accounts=%+v", changed, dest, list.Accounts)
	}
	if list.find(subID).DesktopInstanceID != "" {
		t.Fatalf("subscription account must not be bound to console desktop: %+v", list.find(subID))
	}
	if c := list.find(consoleID); c.DesktopInstanceID != "default" || c.DesktopStatus != "ready" || c.Email != realEmail {
		t.Fatalf("console account did not receive desktop binding cleanly: %+v", c)
	}
}

func TestLoadClaudeAccountsAutoRepairsLegacySynthetic3PEntry(t *testing.T) {
	s := testServer(t)
	raw := claudeAccountList{
		Accounts: []claudeAccount{
			{
				ID:                "8a01dfa9c199d5feb5104bb2",
				Number:            1,
				Name:              "cowork-3p",
				Label:             "cowork-3p@localhost",
				Source:            "managed",
				Status:            "signed_out",
				CodeUnlinked:      true,
				DesktopInstanceID: "default",
				DesktopStatus:     "ready",
				Email:             "cowork-3p@localhost",
				Organization:      "2f7450d9-70e7-4637-9b97-b539b2c4f610",
			},
		},
		Scheduling: (claudeScheduling{}).defaults(),
	}
	if err := writePrivate(s.profile+"/claude-accounts.json", raw); err != nil {
		t.Fatal(err)
	}
	reloaded, err := s.loadClaudeAccounts()
	if err != nil {
		t.Fatal(err)
	}
	a := reloaded.Accounts[0]
	if !a.isConsole() || a.Label != "Claude Console (2f7450d9)" || a.Name != "console" {
		t.Fatalf("expected legacy cowork-3p entry to be repaired on load, got %+v", a)
	}
}
