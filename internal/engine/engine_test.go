package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/moraxyc/cpa-reductant/internal/config"
	"github.com/yetone/magpie/pkg/guard"
	"github.com/yetone/magpie/pkg/redact"
)

func TestEnginePolicyRulesActionsAllowShapeAndStats(t *testing.T) {
	boolFalse := false
	boolTrue := true
	eng := New(&config.Config{
		Secrets:      &boolTrue,
		Personal:     &boolTrue,
		Kinds:        map[string]bool{"ip": true},
		Words:        []string{"ProjectNova"},
		WordsAnyCase: true,
		WordsWhole:   true,
		Rules: []config.RuleConfig{
			{Kind: "CORP_KEY", Prefix: "crp_"},
		},
		Actions: map[string]string{
			"EMAIL": "warn",
		},
		Allow: []string{"45.33.32.156"},
	})
	defer eng.Close()

	// Note: WordsWhole ensures "XProjectNova" is NOT masked while "projectnova" IS masked.
	// Allow lets 45.33.32.156 pass while 93.184.216.34 is masked (via kinds.ip=true).
	// Actions.EMAIL=warn passes bob@acme.io unmasked and counts a warn hit.
	// Custom rule crp_1234567890 is masked as {{CORP_KEY_...}} and restored.
	reqBody := []byte(`{"messages":[{"role":"user","content":"word=projectnova skip=XProjectNova corp=crp_1234567890 ip: 93.184.216.34 allow: 45.33.32.156 mail=bob@acme.io"}]}`)
	masked, err := eng.MaskJSON("route-1", reqBody)
	if err != nil {
		t.Fatalf("MaskJSON failed: %v", err)
	}
	s := string(masked)
	if strings.Contains(s, "word=projectnova") {
		t.Fatalf("expected case-insensitive whole word projectnova to be masked, got %s", s)
	}
	if !strings.Contains(s, "skip=XProjectNova") {
		t.Fatalf("expected partial word XProjectNova to stay unmasked under words_whole, got %s", s)
	}
	if strings.Contains(s, "crp_1234567890") || !strings.Contains(s, "{{CORP_KEY_") {
		t.Fatalf("expected custom rule crp_1234567890 to be masked as CORP_KEY, got %s", s)
	}
	if strings.Contains(s, "93.184.216.34") || !strings.Contains(s, "public-ip-") {
		t.Fatalf("expected IP 93.184.216.34 to be masked as public-ip-*, got %s", s)
	}
	if !strings.Contains(s, "allow: 45.33.32.156") {
		t.Fatalf("expected allowed IP 45.33.32.156 to stay unmasked, got %s", s)
	}
	if !strings.Contains(s, "mail=bob@acme.io") {
		t.Fatalf("expected warned email to stay unmasked, got %s", s)
	}

	restored := string(eng.RestoreJSON(masked))
	if !strings.Contains(restored, "projectnova") || !strings.Contains(restored, "crp_1234567890") || !strings.Contains(restored, "93.184.216.34") {
		t.Fatalf("expected RestoreJSON to restore masked values, got %s", restored)
	}

	// Verify action=block works for non-TERM kinds too.
	eng.Update(&config.Config{
		Secrets:  &boolFalse,
		Personal: &boolTrue,
		Actions:  map[string]string{"EMAIL": "block"},
	})
	if _, err := eng.MaskJSON("route-1", []byte(`{"text":"contact bob@acme.io"}`)); !errors.Is(err, ErrBlocked) {
		t.Fatalf("expected ErrBlocked for EMAIL action=block, got %v", err)
	}

	st := eng.Status()
	if st.Stats.RequestsTotal != 2 || st.Stats.RequestsMasked != 1 || st.Stats.RequestsBlocked != 1 {
		t.Fatalf("unexpected request stats: %+v", st.Stats)
	}
	if st.Stats.HitsWarned != 1 || st.Stats.HitsBlocked != 1 || st.Stats.HitsMasked < 3 {
		t.Fatalf("unexpected hit stats: %+v", st.Stats)
	}
}

func TestEnginePreviewDoesNotMutateStatsOrMemory(t *testing.T) {
	eng := New(&config.Config{
		Shape: true,
		Words: []string{"SYNTHETIC-PREVIEW-ONLY"},
	})
	defer eng.Close()

	res, err := eng.Preview(context.Background(), "token=sk-ant-api03-1234567890abcdefghij word=SYNTHETIC-PREVIEW-ONLY")
	if err != nil {
		t.Fatalf("Preview failed: %v", err)
	}
	if strings.Contains(res.Masked, "sk-ant-api03-1234567890abcdefghij") || strings.Contains(res.Masked, "SYNTHETIC-PREVIEW-ONLY") {
		t.Fatalf("expected secrets and words masked in preview, got %q", res.Masked)
	}
	if strings.Contains(res.Masked, "{{API_KEY_") {
		t.Fatalf("expected shape=true to emit synthetic key instead of {{API_KEY_...}}, got %q", res.Masked)
	}
	if len(res.Hits) != 2 {
		t.Fatalf("expected 2 preview hits, got %d (%+v)", len(res.Hits), res.Hits)
	}

	// Preview must not increment request stats or store values for RestoreJSON.
	if st := eng.Status(); st.Stats.RequestsTotal != 0 || st.Stats.HitsTotal != 0 {
		t.Fatalf("expected Preview not to mutate stats, got %+v", st.Stats)
	}
	payload, _ := json.Marshal(map[string]string{"text": res.Masked})
	if got := string(eng.RestoreJSON(payload)); strings.Contains(got, "SYNTHETIC-PREVIEW-ONLY") {
		t.Fatalf("expected Preview placeholder not to be stored for RestoreJSON, got %s", got)
	}
}

func TestEngineKeyPathSubprocess(t *testing.T) {
	keyPath := os.Getenv("CPA_TEST_KEY_PATH")
	if keyPath == "" {
		return
	}
	eng := New(&config.Config{
		KeyPath: keyPath,
		Words:   []string{"SYNTHETIC-PERSIST-TERM"},
	})
	defer eng.Close()
	masked, err := eng.MaskJSON("route-1", []byte(`{"text":"SYNTHETIC-PERSIST-TERM"}`))
	if err != nil {
		t.Fatalf("MaskJSON: %v", err)
	}
	fmt.Printf("MASKED=%s\n", masked)
}

func TestEngineKeyPathPersistenceAcrossRestarts(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "nested", "reductant.key")
	runOnce := func() string {
		cmd := exec.Command(os.Args[0], "-test.run=^TestEngineKeyPathSubprocess$")
		cmd.Env = append(os.Environ(), "CPA_TEST_KEY_PATH="+keyPath)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("subprocess failed: %v\n%s", err, out)
		}
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "MASKED=") {
				return strings.TrimPrefix(line, "MASKED=")
			}
		}
		t.Fatalf("missing MASKED= output:\n%s", out)
		return ""
	}

	first := runOnce()
	fi, err := os.Stat(keyPath)
	if err != nil || fi.Size() != 32 {
		t.Fatalf("expected 32-byte key file at %s, err=%v size=%v", keyPath, err, fi)
	}
	second := runOnce()
	if first != second {
		t.Fatalf("expected deterministic placeholder across restarts, got %q != %q", first, second)
	}
}

func TestEngineSentMemoSubprocess(t *testing.T) {
	keyPath := os.Getenv("CPA_TEST_SENT_KEY_PATH")
	phase := os.Getenv("CPA_TEST_SENT_PHASE")
	if keyPath == "" || phase == "" {
		return
	}
	eng := New(&config.Config{
		KeyPath: keyPath,
	})
	defer eng.Close()

	const secret = "Wm6cacheCc29qy"
	sys := "You are an agent. Staging deploys with " + secret + " for now."
	buildBody := func(outs []string) []byte {
		var turns []string
		for i, out := range outs {
			id := fmt.Sprintf("t%d", i)
			turns = append(turns,
				`{"role":"assistant","content":[{"type":"tool_use","id":"`+id+`","name":"bash","input":{"cmd":"cat .env"}}]}`,
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"`+id+`","content":"`+out+`"}]}`,
			)
		}
		return []byte(`{"model":"claude-test","messages":[{"role":"user","content":"read it"},` + strings.Join(turns, ",") + `],"system":"` + sys + `"}`)
	}

	switch phase {
	case "before":
		_, err := eng.MaskJSON("claude-test", buildBody([]string{"PORT=8080"}))
		if err != nil {
			t.Fatalf("turn 1: %v", err)
		}
		out, err := eng.MaskJSON("claude-test", buildBody([]string{"PORT=8080", "DB_PASSWORD=" + secret}))
		if err != nil {
			t.Fatalf("turn 2: %v", err)
		}
		fmt.Printf("BODY=%s\n", out)
	case "preview":
		body := buildBody([]string{"PORT=8080", "DB_PASSWORD=" + secret, "PORT=8081"})
		out := redact.PreviewJSON(body, redact.Options{Secrets: true, Personal: true, Route: "claude-test"})
		fmt.Printf("BODY=%s\n", out)
	case "after":
		out, err := eng.MaskJSON("claude-test", buildBody([]string{"PORT=8080", "DB_PASSWORD=" + secret, "PORT=8081"}))
		if err != nil {
			t.Fatalf("turn 3: %v", err)
		}
		fmt.Printf("BODY=%s\n", out)
	default:
		t.Fatalf("unknown phase %q", phase)
	}
}

func TestEngineSentMemoPreservesPromptPrefixAcrossRestarts(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "nested", "reductant.key")
	runPhase := func(phase string) string {
		cmd := exec.Command(os.Args[0], "-test.run=^TestEngineSentMemoSubprocess$")
		cmd.Env = append(os.Environ(),
			"CPA_TEST_SENT_KEY_PATH="+keyPath,
			"CPA_TEST_SENT_PHASE="+phase,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("subprocess phase %s failed: %v\n%s", phase, err, out)
		}
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "BODY=") {
				return strings.TrimPrefix(line, "BODY=")
			}
		}
		t.Fatalf("missing BODY= output for phase %s:\n%s", phase, out)
		return ""
	}

	before := runPhase("before")
	sentPath := sentPathForKeyPath(keyPath)
	fi, err := os.Stat(sentPath)
	if err != nil || fi.Size() == 0 {
		t.Fatalf("expected non-empty sent memo file at %s, err=%v size=%v", sentPath, err, fi)
	}

	snapshot, err := os.ReadFile(sentPath)
	if err != nil {
		t.Fatal(err)
	}
	preview := runPhase("preview")
	if got, err := os.ReadFile(sentPath); err != nil || !reflect.DeepEqual(snapshot, got) {
		t.Fatalf("preview changed the persisted sent memo: %v", err)
	}
	after := runPhase("after")
	if preview != after {
		t.Fatalf("preview did not replay persisted masking: %s vs %s", preview, after)
	}
	beforeSysIdx := strings.Index(before, `],"system"`)
	afterSysIdx := strings.Index(after, `],"system"`)
	if beforeSysIdx < 0 || afterSysIdx < 0 {
		t.Fatalf("missing system suffix in bodies:\nbefore=%s\nafter=%s", before, after)
	}
	if before[beforeSysIdx:] != after[afterSysIdx:] {
		t.Fatalf("system prompt changed across restart:\nbefore=%s\nafter=%s", before[beforeSysIdx:], after[afterSysIdx:])
	}
	if !strings.HasPrefix(after, before[:beforeSysIdx]) {
		t.Fatalf("message prefix changed across restart:\nbefore=%s\nafter=%s", before[:beforeSysIdx], after)
	}
}

func TestEngineTelemetryRestoreEventsAndKeyPathLock(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "reductant.key")
	secret := "sk-ant-api03-telemetrysecretvalue123456"
	warned := "bob@acme.io"
	eng := New(&config.Config{
		KeyPath: keyPath,
		Actions: map[string]string{"EMAIL": "warn"},
	})
	defer eng.Close()

	var logs []string
	eng.SetLogger(func(level, callbackID, msg string, fields map[string]any) {
		logs = append(logs, fmt.Sprintf("%s:%s:%s", level, callbackID, msg))
	})

	reqBody := []byte(fmt.Sprintf(`{"messages":[{"role":"user","content":"key=%s mail=%s"}]}`, secret, warned))
	masked, err := eng.MaskRequest(context.Background(), RequestMeta{
		Route:          "claude-test",
		Protocol:       config.ProtocolClaude,
		Model:          "claude-test",
		HostCallbackID: "cb-1",
	}, reqBody)
	if err != nil {
		t.Fatalf("MaskRequest: %v", err)
	}
	if strings.Contains(string(masked), secret) {
		t.Fatalf("secret should be masked: %s", masked)
	}
	if len(logs) == 0 || !strings.Contains(logs[0], "cb-1") {
		t.Fatalf("expected host logger to receive warn hit with callback ID, got %v", logs)
	}

	restored, restoredCount := eng.RestoreResponseWithMeta(RequestMeta{
		Protocol: config.ProtocolClaude,
		Model:    "claude-test",
	}, "application/json", masked)
	if restoredCount != 1 || !strings.Contains(string(restored), secret) {
		t.Fatalf("expected 1 placeholder restored with secret back, count=%d out=%s", restoredCount, restored)
	}

	eng.RecordStreamRestore(RequestMeta{
		Protocol: config.ProtocolOpenAI,
		Model:    "gpt-test",
		Stream:   true,
	}, 128, map[string]int{"{{API_KEY_abcd1234}}": 2}, 0, 5*1e6, nil)

	eng.RecordStreamRestore(RequestMeta{
		Protocol:       config.ProtocolOpenAI,
		Model:          "gpt-test",
		Stream:         true,
		HostCallbackID: "cb-2",
	}, 64, nil, 0, 2*1e6, errors.New("upstream EOF"))

	// Changing key_path after redaction started should report key_path_error and key_path_active=false.
	eng.Update(&config.Config{
		KeyPath: filepath.Join(t.TempDir(), "other.key"),
	})

	st := eng.StatusWithOptions(10, "")
	if !st.Policy.KeyPathConfigured || st.Policy.KeyPathActive || st.Policy.KeyPathError == "" {
		t.Fatalf("expected KeyPathError after post-lock reconfigure, got %+v", st.Policy)
	}
	if st.Stats.ResponsesTotal != 1 || st.Stats.ResponsesRestored != 1 ||
		st.Stats.StreamsTotal != 2 || st.Stats.StreamsRestored != 1 || st.Stats.StreamsFailed != 1 ||
		st.Stats.PlaceholdersRestored != 3 {
		t.Fatalf("unexpected restore stats: %+v", st.Stats)
	}
	if st.Stats.BytesMaskedIn == 0 || st.Stats.BytesRestoredOut == 0 || st.Stats.MaskLatency.Count != 1 || st.Stats.RestoreLatency.Count != 3 {
		t.Fatalf("unexpected bytes/latency stats: %+v", st.Stats)
	}
	if st.Stats.ByProtocol[config.ProtocolClaude].PlaceholdersRestored != 1 || st.Stats.ByModel["gpt-test"].PlaceholdersRestored != 2 {
		t.Fatalf("unexpected dimension stats: protocol=%+v model=%+v", st.Stats.ByProtocol, st.Stats.ByModel)
	}
	if len(st.RecentEvents) != 4 {
		t.Fatalf("expected 4 recent events, got %d (%+v)", len(st.RecentEvents), st.RecentEvents)
	}
	rawStatus, _ := json.Marshal(st)
	if strings.Contains(string(rawStatus), secret) || strings.Contains(string(rawStatus), warned) {
		t.Fatalf("telemetry JSON must never contain raw secret or warned plaintext: %s", rawStatus)
	}

	onlyErrors := eng.StatusWithOptions(10, "error")
	if len(onlyErrors.RecentEvents) != 1 || onlyErrors.RecentEvents[0].Action != "error" {
		t.Fatalf("expected action=error filter to return 1 event, got %+v", onlyErrors.RecentEvents)
	}
}

func TestEngineDebugCaptureLifecycleAndTTL(t *testing.T) {
	eng := New(&config.Config{
		Words: []string{"SYNTHETIC-CAPTURE-ALPHA", "SYNTHETIC-CAPTURE-BETA"},
	})
	defer eng.Close()

	if eng.BeginCapture() != 0 {
		t.Fatalf("expected BeginCapture to return 0 when disabled")
	}
	if _, err := eng.MaskJSON("m1", []byte(`{"text":"SYNTHETIC-CAPTURE-ALPHA"}`)); err != nil {
		t.Fatalf("MaskJSON while disabled: %v", err)
	}
	if snap := eng.DebugCaptureSnapshot(0, 0, "", ""); snap.Enabled || len(snap.Entries) != 0 {
		t.Fatalf("expected empty disabled snapshot, got %+v", snap)
	}

	snap := eng.ConfigureDebugCapture(true, 5*time.Minute, 2, false)
	if !snap.Enabled || snap.MaxEntries != 2 || snap.RemainingSeconds <= 0 {
		t.Fatalf("unexpected enabled snapshot: %+v", snap)
	}

	// Capture #1: Mask + Restore.
	cid1 := eng.BeginCapture()
	if cid1 == 0 {
		t.Fatalf("expected non-zero capture ID when enabled")
	}
	raw1 := []byte(`{"messages":[{"role":"user","content":"hello SYNTHETIC-CAPTURE-ALPHA"}]}`)
	masked1, err := eng.MaskRequest(context.Background(), RequestMeta{
		Protocol:  config.ProtocolClaude,
		Model:     "claude-test",
		CaptureID: cid1,
	}, raw1)
	if err != nil {
		t.Fatalf("MaskRequest #1: %v", err)
	}
	restored1, n1 := eng.RestoreResponseWithMeta(RequestMeta{
		Protocol:  config.ProtocolClaude,
		Model:     "claude-test",
		CaptureID: cid1,
	}, "application/json", masked1)
	if n1 != 1 || !strings.Contains(string(restored1), "SYNTHETIC-CAPTURE-ALPHA") {
		t.Fatalf("expected restored response #1, n=%d out=%s", n1, restored1)
	}

	// Capture #2 & #3 with max_entries=2 should retain #2 and #3 (newest first).
	for _, term := range []string{"SYNTHETIC-CAPTURE-BETA", "SYNTHETIC-CAPTURE-ALPHA"} {
		if _, err := eng.MaskRequest(context.Background(), RequestMeta{
			Protocol: config.ProtocolOpenAI,
			Model:    "gpt-test",
		}, []byte(`{"text":"`+term+`"}`)); err != nil {
			t.Fatalf("MaskRequest: %v", err)
		}
	}

	snap = eng.DebugCaptureSnapshot(0, 0, "", "")
	if snap.EntriesCount != 2 || len(snap.Entries) != 2 {
		t.Fatalf("expected 2 retained entries with max_entries=2, got count=%d len=%d", snap.EntriesCount, len(snap.Entries))
	}
	if snap.Entries[0].ID <= snap.Entries[1].ID {
		t.Fatalf("expected newest-first order, got ids %d, %d", snap.Entries[0].ID, snap.Entries[1].ID)
	}

	// Check exact plaintext capture on #1 before eviction using fresh capture.
	snap = eng.ConfigureDebugCapture(true, 5*time.Minute, 10, true)
	if len(snap.Entries) != 0 {
		t.Fatalf("expected clear=true to reset entries, got %d", len(snap.Entries))
	}
	cid := eng.BeginCapture()
	masked, err := eng.MaskRequest(context.Background(), RequestMeta{
		Protocol:  config.ProtocolClaude,
		Model:     "claude-test",
		CaptureID: cid,
	}, raw1)
	if err != nil {
		t.Fatalf("MaskRequest: %v", err)
	}
	_, _ = eng.RestoreResponseWithMeta(RequestMeta{
		Protocol:  config.ProtocolClaude,
		Model:     "claude-test",
		CaptureID: cid,
	}, "application/json", masked)

	snap = eng.DebugCaptureSnapshot(0, cid, "", "")
	if len(snap.Entries) != 1 {
		t.Fatalf("expected 1 entry for id=%d, got %d", cid, len(snap.Entries))
	}
	ev := snap.Entries[0]
	if ev.RawRequest != string(raw1) || ev.MaskedRequest != string(masked) {
		t.Fatalf("unexpected raw/masked bodies: %+v", ev)
	}
	if len(ev.Replacements) != 1 || ev.Replacements[0].Original != "SYNTHETIC-CAPTURE-ALPHA" || !strings.HasPrefix(ev.Replacements[0].Placeholder, "{{TERM_") {
		t.Fatalf("unexpected replacements: %+v", ev.Replacements)
	}
	if ev.RestoredCount != 1 || len(ev.RestoredItems) != 1 || ev.RestoredItems[0].Original != "SYNTHETIC-CAPTURE-ALPHA" || ev.RestoredItems[0].Count != 1 {
		t.Fatalf("unexpected restored items: %+v", ev.RestoredItems)
	}

	// TTL expiry disables new captures while preserving existing entries until cleared.
	eng.ConfigureDebugCapture(true, 1*time.Millisecond, 0, false)
	time.Sleep(10 * time.Millisecond)
	snap = eng.DebugCaptureSnapshot(0, 0, "", "")
	if snap.Enabled || len(snap.Entries) != 1 {
		t.Fatalf("expected expired capture to auto-disable and keep entries, got %+v", snap)
	}
	if eng.BeginCapture() != 0 {
		t.Fatalf("expected BeginCapture to return 0 after TTL expiry")
	}

	cleared := eng.ClearDebugCapture()
	if len(cleared.Entries) != 0 || cleared.EntriesCount != 0 {
		t.Fatalf("expected ClearDebugCapture to empty entries, got %+v", cleared)
	}

	// Truncation preserves head + tail and valid UTF-8 boundaries.
	bigPrefix := strings.Repeat("a", captureHeadBytes-1) + "中文中间"
	bigMiddle := strings.Repeat("m", MaxCaptureBodyBytes())
	bigTail := "尾部中文" + strings.Repeat("z", 1024)
	big := []byte(bigPrefix + bigMiddle + bigTail)
	truncStr, total, truncated := truncateCaptureBytes(big, MaxCaptureBodyBytes())
	if !truncated || total != len(big) || len(truncStr) > MaxCaptureBodyBytes() {
		t.Fatalf("unexpected truncation result: len=%d total=%d truncated=%v", len(truncStr), total, truncated)
	}
	if !utf8.ValidString(truncStr) {
		t.Fatalf("expected valid UTF-8 after head+tail truncation")
	}
	if !strings.HasPrefix(truncStr, "aaaa") || !strings.Contains(truncStr, "... [omitted ") || !strings.HasSuffix(truncStr, bigTail) {
		t.Fatalf("expected head+tail marker preservation, got prefix=%q suffix=%q", truncStr[:32], truncStr[len(truncStr)-64:])
	}

	// CaptureBuffer preserves head + tail incrementally across chunked writes.
	cb := NewCaptureBuffer(MaxCaptureBodyBytes())
	for off := 0; off < len(big); off += 4097 {
		end := min(len(big), off+4097)
		cb.Write(big[off:end])
	}
	cbBytes, cbTotal, cbTrunc := cb.Snapshot()
	if !cbTrunc || cbTotal != len(big) || len(cbBytes) > MaxCaptureBodyBytes() || !utf8.Valid(cbBytes) {
		t.Fatalf("unexpected CaptureBuffer snapshot: len=%d total=%d trunc=%v valid=%v", len(cbBytes), cbTotal, cbTrunc, utf8.Valid(cbBytes))
	}
	if !strings.Contains(string(cbBytes), "... [omitted ") || !strings.HasSuffix(string(cbBytes), bigTail) {
		t.Fatalf("expected CaptureBuffer to preserve head+tail, suffix=%q", string(cbBytes[len(cbBytes)-64:]))
	}
}

func TestEnginePerRoutePolicyOverrides(t *testing.T) {
	cfg, err := config.Parse([]byte(`
words: [SYNTHETIC-POLICY-TERM]
policies:
  - name: strict-claude
    models: ["claude-*"]
    block_terms: true
  - name: warn-email-openai
    protocols: [openai]
    actions:
      EMAIL: warn
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	eng := New(cfg)
	defer eng.Close()

	// claude-* should block on SYNTHETIC-POLICY-TERM.
	if _, err := eng.MaskRequest(context.Background(), RequestMeta{
		Protocol: config.ProtocolClaude,
		Model:    "claude-sonnet-4",
	}, []byte(`{"text":"SYNTHETIC-POLICY-TERM"}`)); !errors.Is(err, ErrBlocked) {
		t.Fatalf("expected ErrBlocked for claude-sonnet-4, got %v", err)
	}

	// openai gpt-5 should mask SYNTHETIC-POLICY-TERM and only warn on email.
	masked, err := eng.MaskRequest(context.Background(), RequestMeta{
		Protocol: config.ProtocolOpenAI,
		Model:    "gpt-5",
	}, []byte(`{"text":"SYNTHETIC-POLICY-TERM alice@contoso.io"}`))
	if err != nil {
		t.Fatalf("expected gpt-5 to succeed, got %v", err)
	}
	if strings.Contains(string(masked), "SYNTHETIC-POLICY-TERM") {
		t.Fatalf("expected term to be masked on gpt-5: %s", masked)
	}
	if !strings.Contains(string(masked), "alice@contoso.io") {
		t.Fatalf("expected email to pass through with warn on openai: %s", masked)
	}

	st := eng.Status()
	if st.Policy.PoliciesCount != 2 || st.Stats.HitsWarned == 0 {
		t.Fatalf("expected PoliciesCount=2 and warn hit recorded, got policies=%d warned=%d", st.Policy.PoliciesCount, st.Stats.HitsWarned)
	}
}

func TestUSCCToolArgumentPolicy(t *testing.T) {
	const code = "91310115AB00000001"
	const body = `{"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"review_invoice","input":{"unified_social_credit_code":"` + code + `","order_id":"91310115A00000000A"}}]}]}`
	for _, tc := range []struct {
		name, yaml string
		enabled    bool
	}{
		{"default", "", false},
		{"on", "kinds: {uscc: true}", true},
		{"personal off", "personal: false\nkinds: {uscc: true}", false},
		{"model override", "policies: [{models: [invoice], kinds: {uscc: true}}]", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Parse([]byte(tc.yaml))
			if err != nil {
				t.Fatal(err)
			}
			eng := New(cfg)
			defer eng.Close()
			preview, err := eng.PreviewWithOptions(context.Background(), PreviewRequest{Mode: PreviewModeJSON, Text: body, Model: "invoice"})
			if err != nil {
				t.Fatal(err)
			}
			out, err := eng.MaskRequest(context.Background(), RequestMeta{Model: "invoice", Route: "invoice"}, []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			for _, got := range []string{preview.Masked, string(out)} {
				if strings.Contains(got, code) == tc.enabled || strings.Contains(got, "{{USCC_") != tc.enabled || !strings.Contains(got, "91310115A00000000A") {
					t.Fatalf("unexpected USCC masking: %s", got)
				}
			}
			if got := eng.RestoreJSON(out); string(got) != body {
				t.Fatalf("restore: %s", got)
			}
		})
	}
}

func TestEnginePreviewJSONAndWhatIfOverrides(t *testing.T) {
	cfg, err := config.Parse([]byte(`
words: [SYNTHETIC-PREVIEW-JSON-ONLY]
policies:
  - name: block-claude
    models: ["claude-*"]
    block_terms: true
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	eng := New(cfg)
	defer eng.Close()

	// JSON mode preserves kept protocol keys (model, id, role) while masking content and tool_use input fields.
	sample := `{
		"model": "claude-sonnet-4",
		"id": "SYNTHETIC-PREVIEW-JSON-ONLY",
		"messages": [
			{"role": "user", "content": "reach alice@contoso.io about SYNTHETIC-PREVIEW-JSON-ONLY"},
			{"role": "assistant", "content": [{"type": "tool_use", "id": "tu_1", "name": "lookup", "input": {"name": "SYNTHETIC-PREVIEW-JSON-ONLY"}}]}
		]
	}`
	res, err := eng.PreviewWithOptions(context.Background(), PreviewRequest{
		Text:  sample,
		Mode:  PreviewModeJSON,
		Model: "claude-sonnet-4",
	})
	if err != nil {
		t.Fatalf("PreviewWithOptions json: %v", err)
	}
	if res.Mode != PreviewModeJSON || !res.Blocked {
		t.Fatalf("expected mode=json and blocked=true for claude-sonnet-4, got %+v", res)
	}
	if !strings.Contains(res.Masked, `"model": "claude-sonnet-4"`) {
		t.Fatalf("expected model key preserved: %s", res.Masked)
	}
	if !strings.Contains(res.Masked, `"id": "SYNTHETIC-PREVIEW-JSON-ONLY"`) {
		t.Fatalf("expected top-level id key preserved: %s", res.Masked)
	}
	if strings.Contains(res.Masked, "alice@contoso.io") {
		t.Fatalf("expected email masked in message content: %s", res.Masked)
	}
	// Tool input "name" must be masked even though top-level "name" is kept.
	if strings.Contains(res.Masked, `"name": "SYNTHETIC-PREVIEW-JSON-ONLY"`) {
		t.Fatalf("expected tool_use input.name to be masked: %s", res.Masked)
	}
	// Verify preview did not store placeholder or mutate stats.
	for _, h := range res.Hits {
		if h.Kind == "TERM" && h.Placeholder != "" {
			if _, ok := redact.Value(h.Placeholder); ok {
				t.Fatalf("preview unexpectedly persisted placeholder %s", h.Placeholder)
			}
		}
	}
	if eng.Status().Stats.RequestsTotal != 0 {
		t.Fatalf("preview must not mutate stats")
	}

	// What-if override: add temporary allow and extra word without mutating engine config.
	shapeOn := true
	whatIf, err := eng.PreviewWithOptions(context.Background(), PreviewRequest{
		Text: "contact alice@contoso.io about TEMP-WHATIF-WORD",
		Override: &config.PolicyFields{
			Words: []string{"TEMP-WHATIF-WORD"},
			Allow: []string{"alice@contoso.io"},
			Shape: &shapeOn,
		},
	})
	if err != nil {
		t.Fatalf("what-if preview: %v", err)
	}
	if !strings.Contains(whatIf.Masked, "alice@contoso.io") {
		t.Fatalf("expected override allow to pass email unmasked: %s", whatIf.Masked)
	}
	if strings.Contains(whatIf.Masked, "TEMP-WHATIF-WORD") {
		t.Fatalf("expected override word to be masked: %s", whatIf.Masked)
	}

	// Invalid mode / invalid JSON / invalid override return ErrInvalidPreviewRequest.
	for _, bad := range []PreviewRequest{
		{Text: "hi", Mode: "xml"},
		{Text: "{not-json", Mode: PreviewModeJSON},
		{Text: "hi", Override: &config.PolicyFields{Actions: map[string]string{"EMAIL": "drop"}}},
	} {
		if _, err := eng.PreviewWithOptions(context.Background(), bad); !errors.Is(err, ErrInvalidPreviewRequest) {
			t.Fatalf("expected ErrInvalidPreviewRequest for %+v, got %v", bad, err)
		}
	}
}

func TestEnginePreviewJSONMatchesMaskJSONDefinitions(t *testing.T) {
	word := "SYNTHETIC-DEF-SYNC-WORD"
	eng := New(&config.Config{
		Words: []string{word},
	})
	defer eng.Close()

	sample := []byte(`{
		"model": "gpt-5",
		"stream_options": {"reasoning_summary_delivery": "` + word + `"},
		"client_metadata": {"turn": "` + word + `"},
		"output_config": {"format": "` + word + `", "description": "desc ` + word + `"},
		"reasoning": {"summary": "` + word + `"},
		"include": ["` + word + `"],
		"input": [
			{"type": "additional_tools", "tools": [{"name": "` + word + `", "grammar": "` + word + `", "description": "tool ` + word + `"}]},
			{"type": "message", "role": "user", "content": "body ` + word + `"}
		]
	}`)

	prev, err := eng.PreviewWithOptions(context.Background(), PreviewRequest{
		Text: string(sample),
		Mode: PreviewModeJSON,
	})
	if err != nil {
		t.Fatalf("PreviewWithOptions json: %v", err)
	}
	masked, err := eng.MaskJSON("preview-parity-route", sample)
	if err != nil {
		t.Fatalf("MaskJSON: %v", err)
	}

	var prevObj, maskedObj any
	if err := json.Unmarshal([]byte(prev.Masked), &prevObj); err != nil {
		t.Fatalf("unmarshal preview: %v", err)
	}
	if err := json.Unmarshal(masked, &maskedObj); err != nil {
		t.Fatalf("unmarshal masked: %v", err)
	}
	prevNorm, _ := json.Marshal(prevObj)
	maskedNorm, _ := json.Marshal(maskedObj)
	if string(prevNorm) != string(maskedNorm) {
		t.Fatalf("preview JSON diverged from MaskJSON:\npreview: %s\nmasked:  %s", prevNorm, maskedNorm)
	}
	// Spot-check that protocol definition values stayed intact while descriptions and user input were masked.
	if !strings.Contains(prev.Masked, `"reasoning_summary_delivery": "`+word+`"`) ||
		!strings.Contains(prev.Masked, `"turn": "`+word+`"`) ||
		!strings.Contains(prev.Masked, `"grammar": "`+word+`"`) {
		t.Fatalf("expected protocol definition values preserved: %s", prev.Masked)
	}
	if strings.Contains(prev.Masked, "desc "+word) || strings.Contains(prev.Masked, "tool "+word) || strings.Contains(prev.Masked, "body "+word) {
		t.Fatalf("expected descriptions and user content masked: %s", prev.Masked)
	}
}

func TestEnginePreviewJSONSignedBlockMatchesMaskJSONSentMemo(t *testing.T) {
	const (
		route       = "preview-signed-sent-memo-model"
		secret      = "violetCedarSignedValue7319"
		laterSecret = "amberBirchSignedValue8421"
		previewOnly = "silverWillowPreviewValue9532"
	)
	secrets := true
	eng := New(&config.Config{Secrets: &secrets, KeyPath: filepath.Join(t.TempDir(), "key")})
	defer eng.Close()
	ctx := context.Background()
	mask := func(body string) string {
		t.Helper()
		masked, err := eng.MaskRequest(ctx, RequestMeta{Route: route, Model: route}, []byte(body))
		if err != nil {
			t.Fatalf("MaskRequest: %v", err)
		}
		return string(masked)
	}
	preview := func(body string) string {
		t.Helper()
		res, err := eng.PreviewWithOptions(ctx, PreviewRequest{Text: body, Mode: PreviewModeJSON, Model: " " + route + " "})
		if err != nil {
			t.Fatalf("PreviewWithOptions: %v", err)
		}
		return res.Masked
	}
	teach := func(value string) {
		t.Helper()
		body := fmt.Sprintf(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"cfg","input":{"api_secret":%q}}]}]}`, value)
		if got := mask(body); strings.Contains(got, value) || !hasPlaceholder(got) {
			t.Fatalf("tool argument was not masked: %s", got)
		}
	}

	sent := fmt.Sprintf(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"earlier note mentioning %s","signature":"sig-test-1"}]}]}`, secret)
	if got := mask(sent); got != sent {
		t.Fatalf("initial signed block changed: %s", got)
	}
	teach(secret)
	stats := eng.Status().Stats
	if got := preview(sent); !strings.Contains(got, "earlier note mentioning "+secret) || !strings.Contains(got, "sig-test-1") {
		t.Fatalf("preview changed the previously sent signed block: %s", got)
	}

	unseen := fmt.Sprintf(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"new note mentioning %s and %s","signature":"sig-test-2"},{"type":"tool_use","id":"signed","name":"cfg","input":{"api_secret":"signedToolLiteral"}}]},{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"cfg","input":{"api_secret":%q}}]}]}`, secret, laterSecret, previewOnly)
	got := preview(unseen)
	if strings.Contains(got, secret) || !strings.Contains(got, laterSecret) || strings.Contains(got, previewOnly) || !strings.Contains(got, "signedToolLiteral") || !hasPlaceholder(got) {
		t.Fatalf("preview did not mask only the known and named secrets: %s", got)
	}
	if after := eng.Status().Stats; !reflect.DeepEqual(after, stats) {
		t.Fatalf("preview changed stats: before %+v, after %+v", stats, after)
	}
	if restored := eng.RestoreJSON([]byte(got)); strings.Contains(string(restored), previewOnly) {
		t.Fatalf("preview stored a reversible placeholder: %s", restored)
	}
	if got := mask(sent); got != sent {
		t.Fatalf("MaskRequest changed the previously sent signed block: %s", got)
	}

	// An unseen preview must not pin the spans before this second value is learned.
	teach(laterSecret)
	unseen = strings.Replace(unseen, previewOnly, "differentToolArgument6403", 1)
	if got := mask(unseen); strings.Contains(got, secret) || strings.Contains(got, laterSecret) {
		t.Fatalf("MaskRequest reused stale preview spans: %s", got)
	}
}

func hasPlaceholder(s string) bool {
	for i := 0; i < len(s); {
		j := strings.Index(s[i:], "{{")
		if j < 0 {
			return false
		}
		i += j
		if redact.PlaceholderLen(s[i:]) > 0 {
			return true
		}
		i += 2
	}
	return false
}

func TestPreviewJSONToolSecretPolicies(t *testing.T) {
	const value = "syntheticToolSecretPreview0418"
	body := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"cfg","input":{"api_secret":"` + value + `"}}]}]}`)
	for _, tc := range []struct {
		name   string
		opts   redact.Options
		masked bool
		hits   int
	}{
		{"allow", redact.Options{Secrets: true, Allow: []string{value}}, false, 0},
		{"warn", redact.Options{Secrets: true, Actions: map[string]string{"SECRET": redact.Warn}}, false, 1},
		{"block", redact.Options{Secrets: true, Actions: map[string]string{"SECRET": redact.Block}}, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits []redact.Hit
			tc.opts.Seen = func(h redact.Hit) { hits = append(hits, h) }
			preview := redact.PreviewJSON(body, tc.opts)
			if hasPlaceholder(string(preview)) != tc.masked || len(hits) != tc.hits {
				t.Fatalf("preview=%s hits=%v", preview, hits)
			}
			previewHits := hits
			hits = nil
			actual, _ := redact.MaskJSON(body, tc.opts)
			if string(preview) != string(actual) || !reflect.DeepEqual(previewHits, hits) {
				t.Fatalf("preview %s %v != request %s %v", preview, previewHits, actual, hits)
			}
		})
	}
}

func TestEngineAllowWildcardsAndPhoneContext(t *testing.T) {
	dir := writeMarkerModelDir(t)
	eng := New(&config.Config{
		Rules: []config.RuleConfig{
			{Kind: "SECRET", Regex: `binedge-rule-[0-9]{4}`},
		},
		Allow: []string{"binedge-*", "*@ops.kelvarn.io", "sk-*"},
		Model: config.ModelConfig{
			Enabled: true,
			Dir:     dir,
		},
	})
	defer eng.Close()

	eng.model.loader = func(string) (spanFinder, error) {
		return fakeSpanFinder{fn: func(text string) []guard.Span {
			var spans []guard.Span
			for _, tok := range []string{"binedge-7b0pfgcdddd3", "edgebin-7b0pfgcdddd3"} {
				if idx := strings.Index(text, tok); idx >= 0 {
					spans = append(spans, guard.Span{Start: idx, End: idx + len(tok), Label: "common_secret", Score: 0.95})
				}
			}
			return spans
		}}, nil
	}

	req := `{"messages":[{"role":"user","content":"route binedge-7b0pfgcdddd3 other edgebin-7b0pfgcdddd3 custom binedge-rule-1234 key sk-ant-api03-1234567890abcdefghij mail oncall@ops.kelvarn.io other alice@other.kelvarn.io trace_id=13800138100 size=13800138100 bytes phone=+8613800138015"}]}`
	maskedBytes, err := eng.MaskJSON("allow-wild-route", []byte(req))
	if err != nil {
		t.Fatalf("MaskJSON: %v", err)
	}
	masked := string(maskedBytes)

	for _, kept := range []string{"binedge-7b0pfgcdddd3", "oncall@ops.kelvarn.io", "trace_id=13800138100", "size=13800138100 bytes"} {
		if !strings.Contains(masked, kept) {
			t.Fatalf("expected %q to stay unmasked, got %s", kept, masked)
		}
	}
	for _, mustMask := range []string{"edgebin-7b0pfgcdddd3", "binedge-rule-1234", "sk-ant-api03-1234567890abcdefghij", "alice@other.kelvarn.io", "+8613800138015"} {
		if strings.Contains(masked, mustMask) {
			t.Fatalf("expected %q to be masked, got %s", mustMask, masked)
		}
	}
}

func TestEngineKeepsCopilotReasoningOpaqueAndSealedText(t *testing.T) {
	eng := New(&config.Config{
		Rules: []config.RuleConfig{
			{Kind: "SECRET", Regex: `cop-secret-[0-9]{4}`},
		},
	})
	defer eng.Close()

	opaque := "eyJ2IjoxLCJzaWciOiJjb3Atc2VjcmV0LTExMTEifQ=="
	req := `{"messages":[{"role":"assistant","reasoning_opaque":"` + opaque + `","reasoning_text":"sealed cop-secret-2222","content":"reply cop-secret-3333","tool_calls":[{"id":"call_1","type":"function","function":{"name":"run","arguments":"{\"reasoning_opaque\":\"cop-secret-4444\"}"}}]},{"role":"assistant","reasoning_text":"unsealed cop-secret-5555","content":"ok"}]}`
	maskedBytes, err := eng.MaskJSON("copilot-reasoning", []byte(req))
	if err != nil {
		t.Fatalf("MaskJSON: %v", err)
	}
	masked := string(maskedBytes)

	for _, kept := range []string{opaque, "sealed cop-secret-2222"} {
		if !strings.Contains(masked, kept) {
			t.Fatalf("expected %q to stay unmasked, got %s", kept, masked)
		}
	}
	for _, mustMask := range []string{"cop-secret-3333", "cop-secret-4444", "cop-secret-5555"} {
		if strings.Contains(masked, mustMask) {
			t.Fatalf("expected %q to be masked, got %s", mustMask, masked)
		}
	}
}

func TestEnginePreviewJSONMatchesMaskJSONDataURLAndCopilotReasoning(t *testing.T) {
	eng := New(&config.Config{
		Rules: []config.RuleConfig{
			{Kind: "SECRET", Regex: `prev-secret-[0-9]{4}`},
		},
	})
	defer eng.Close()

	opaque := "eyJ2IjoxLCJzaWciOiJwcmV2LXNlY3JldC0xMTExIn0="
	imgDataURL := "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	sample := []byte(`{
		"model": "gpt-5",
		"messages": [
			{"role": "user", "content": [
				{"type": "image_url", "image_url": {"url": "` + imgDataURL + `"}},
				{"type": "text", "text": "data: {\"email\":\"sse-leak@contoso.io\",\"key\":\"prev-secret-2222\"}"}
			]},
			{"role": "assistant", "reasoning_opaque": "` + opaque + `", "reasoning_text": "sealed prev-secret-3333", "content": "reply prev-secret-4444", "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "run", "arguments": "{\"reasoning_opaque\":\"prev-secret-5555\"}"}}]},
			{"role": "assistant", "reasoning_text": "unsealed prev-secret-6666", "content": "ok"}
		]
	}`)

	prev, err := eng.PreviewWithOptions(context.Background(), PreviewRequest{
		Text: string(sample),
		Mode: PreviewModeJSON,
	})
	if err != nil {
		t.Fatalf("PreviewWithOptions json: %v", err)
	}
	for _, kept := range []string{imgDataURL, opaque, "sealed prev-secret-3333"} {
		if !strings.Contains(prev.Masked, kept) {
			t.Fatalf("expected %q to stay unmasked in preview, got %s", kept, prev.Masked)
		}
	}
	for _, mustMask := range []string{"sse-leak@contoso.io", "prev-secret-2222", "prev-secret-4444", "prev-secret-5555", "prev-secret-6666"} {
		if strings.Contains(prev.Masked, mustMask) {
			t.Fatalf("expected %q to be masked in preview, got %s", mustMask, prev.Masked)
		}
	}
	// Verify preview did not persist any placeholders in memory.
	for _, h := range prev.Hits {
		if h.Placeholder != "" {
			if _, ok := redact.Value(h.Placeholder); ok {
				t.Fatalf("preview unexpectedly persisted placeholder %s", h.Placeholder)
			}
		}
	}

	masked, err := eng.MaskJSON("preview-dataurl-parity", sample)
	if err != nil {
		t.Fatalf("MaskJSON: %v", err)
	}
	var prevObj, maskedObj any
	if err := json.Unmarshal([]byte(prev.Masked), &prevObj); err != nil {
		t.Fatalf("unmarshal preview: %v", err)
	}
	if err := json.Unmarshal(masked, &maskedObj); err != nil {
		t.Fatalf("unmarshal masked: %v", err)
	}
	prevNorm, _ := json.Marshal(prevObj)
	maskedNorm, _ := json.Marshal(maskedObj)
	if string(prevNorm) != string(maskedNorm) {
		t.Fatalf("preview JSON diverged from MaskJSON:\npreview: %s\nmasked:  %s", prevNorm, maskedNorm)
	}
}

func TestEngineTracksUnresolvedPlaceholders(t *testing.T) {
	eng := New(&config.Config{
		Words:          []string{"SYNTHETIC-KNOWN-VAL"},
		ScopeIsolation: true,
	})
	defer eng.Close()

	eng.ConfigureDebugCapture(true, time.Minute, 10, true)
	capID := eng.BeginCapture()
	masked, err := eng.MaskRequest(context.Background(), RequestMeta{
		Protocol:    config.ProtocolClaude,
		Model:       "claude-test",
		CaptureID:   capID,
		CallerScope: "scope-a",
	}, []byte(`{"messages":[{"role":"user","content":"SYNTHETIC-KNOWN-VAL"}]}`))
	if err != nil {
		t.Fatalf("MaskRequest: %v", err)
	}

	// Extract the real placeholder emitted for SYNTHETIC-KNOWN-VAL and pair it with an unknown one.
	var reqObj struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(masked, &reqObj); err != nil {
		t.Fatalf("unmarshal masked: %v", err)
	}
	knownPH := reqObj.Messages[0].Content
	unknownPH := "{{API_KEY_zzzz2222}}"

	respBody := []byte(`{"content":[{"type":"text","text":"known ` + knownPH + ` and unknown ` + unknownPH + ` twice ` + unknownPH + `"}]}`)
	restored, restoredCount := eng.RestoreResponseWithMeta(RequestMeta{
		Protocol:    config.ProtocolClaude,
		Model:       "claude-test",
		CaptureID:   capID,
		CallerScope: "scope-a",
	}, "application/json", respBody)
	if restoredCount != 1 || !strings.Contains(string(restored), "SYNTHETIC-KNOWN-VAL") || !strings.Contains(string(restored), unknownPH) {
		t.Fatalf("unexpected restore result: count=%d body=%s", restoredCount, restored)
	}

	st := eng.StatusWithOptions(10, "")
	if st.Stats.PlaceholdersRestored != 1 || st.Stats.PlaceholdersUnresolved != 2 {
		t.Fatalf("expected restored=1 unresolved=2, got %+v", st.Stats)
	}
	if st.Stats.ByProtocol[config.ProtocolClaude].PlaceholdersUnresolved != 2 || st.Stats.ByModel["claude-test"].PlaceholdersUnresolved != 2 {
		t.Fatalf("expected dimension unresolved=2, protocol=%+v model=%+v", st.Stats.ByProtocol, st.Stats.ByModel)
	}
	if len(st.RecentEvents) == 0 || st.RecentEvents[0].UnresolvedCount != 2 {
		t.Fatalf("expected recent restore event with unresolved_count=2, got %+v", st.RecentEvents)
	}
	capSnap := eng.DebugCaptureSnapshot(10, capID, "", "")
	if len(capSnap.Entries) != 1 || capSnap.Entries[0].UnresolvedCount != 2 {
		t.Fatalf("expected capture entry with unresolved_count=2, got %+v", capSnap.Entries)
	}
	if prom := eng.PrometheusMetrics(); !strings.Contains(prom, "cpa_reductant_placeholders_unresolved_total 2") {
		t.Fatalf("expected prometheus unresolved counter=2, got:\n%s", prom)
	}

	// Verify streaming writer reports unresolved count as well.
	buf := &restoreBuffer{header: http.Header{"Content-Type": {"text/event-stream"}}}
	sw := eng.NewStreamWriterForScope(buf, "scope-a", config.ProtocolClaude, "claude-test")
	_, _ = sw.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"seen " + knownPH + " and " + unknownPH + "\"}}\n\n"))
	sw.Finish()
	if sw.Unresolved() != 1 {
		t.Fatalf("expected stream writer Unresolved()=1, got %d", sw.Unresolved())
	}
}

func TestEnginePreviewJSONDoesNotPopulateCleanMemo(t *testing.T) {
	const (
		route  = "preview-clean-memo-route"
		secret = "qwkxnvRplmztHgfydcBjnk8492"
	)
	secrets := true
	eng := New(&config.Config{Secrets: &secrets, KeyPath: filepath.Join(t.TempDir(), "key")})
	defer eng.Close()
	ctx := context.Background()

	// Exceed Magpie's 32 KiB cleanMemo threshold so MaskJSON would cache clean
	// messages if PreviewJSON did not bypass cleanOf.
	padding := strings.Repeat("benign context text ", 1800)
	largeBody := []byte(`{"model":"` + route + `","messages":[{"role":"user","content":"` + padding + secret + `"}]}`)
	if len(largeBody) < 32<<10 {
		t.Fatalf("test body too short for cleanMemo threshold: %d bytes", len(largeBody))
	}

	prev, err := eng.PreviewWithOptions(ctx, PreviewRequest{
		Text:  string(largeBody),
		Mode:  PreviewModeJSON,
		Model: route,
	})
	if err != nil {
		t.Fatalf("PreviewWithOptions: %v", err)
	}
	if !strings.Contains(prev.Masked, secret) {
		t.Fatalf("expected unseen value to remain unmasked in initial preview")
	}

	teachBody := []byte(`{"model":"` + route + `","messages":[{"role":"user","content":"DB_PASSWORD=` + secret + `"}]}`)
	taught, err := eng.MaskRequest(ctx, RequestMeta{Model: route, Route: route}, teachBody)
	if err != nil {
		t.Fatalf("teach MaskRequest: %v", err)
	}
	if strings.Contains(string(taught), secret) {
		t.Fatalf("expected secret masked while teaching known store: %s", taught)
	}

	masked, err := eng.MaskRequest(ctx, RequestMeta{Model: route, Route: route}, largeBody)
	if err != nil {
		t.Fatalf("large MaskRequest: %v", err)
	}
	if strings.Contains(string(masked), secret) {
		t.Fatalf("MaskRequest skipped message cached as clean by PreviewJSON")
	}
}

func miscopyPlaceholder(t *testing.T, ph string) string {
	t.Helper()
	if len(ph) < 14 || !strings.HasPrefix(ph, "{{") || !strings.HasSuffix(ph, "}}") {
		t.Fatalf("unexpected placeholder format: %q", ph)
	}
	b := []byte(ph)
	pos := len(b) - 3 // last hash character before "}}"
	if b[pos] == 'a' {
		b[pos] = 'b'
	} else {
		b[pos] = 'a'
	}
	return string(b)
}

func TestCollectGivenPlaceholdersOrder(t *testing.T) {
	hits := []redact.Hit{
		{Placeholder: "{{EMAIL_img00001}}"},
		{Placeholder: "{{PHONE_img00002}}", Action: redact.Warn},
		{Placeholder: "{{SECRET_txt00001}}"},
		{Placeholder: "{{SECRET_txt00002}}", Action: redact.Block},
		{Placeholder: "{{TERM_txt00003}}"},
	}
	got := collectGivenPlaceholders(hits, 2)
	want := []string{"{{SECRET_txt00001}}", "{{TERM_txt00003}}", "{{EMAIL_img00001}}"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("collectGivenPlaceholders = %v, want %v", got, want)
	}
}

func TestRestoreGivenMiscopiedAndCrossRequest(t *testing.T) {
	const (
		secretA = "SYNTHETIC-GIVEN-REQ-A-7192"
		secretB = "SYNTHETIC-GIVEN-REQ-B-8304"
	)
	cfg, err := config.Parse([]byte("words:\n  - " + secretA + "\n  - " + secretB + "\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	eng := New(cfg)
	defer eng.Close()

	maskedA, givenA, err := eng.MaskRequestWithGiven(context.Background(), RequestMeta{
		Protocol: config.ProtocolClaude,
		Model:    "claude-test",
	}, []byte(`{"messages":[{"role":"user","content":"`+secretA+`"}]}`))
	if err != nil {
		t.Fatalf("mask A: %v", err)
	}
	phA := termPlaceholderRE.FindString(string(maskedA))
	if phA == "" || len(givenA) != 1 || givenA[0] != phA {
		t.Fatalf("unexpected A placeholder/given: ph=%q given=%v", phA, givenA)
	}

	maskedB, givenB, err := eng.MaskRequestWithGiven(context.Background(), RequestMeta{
		Protocol: config.ProtocolClaude,
		Model:    "claude-test",
	}, []byte(`{"messages":[{"role":"user","content":"`+secretB+`"}]}`))
	if err != nil {
		t.Fatalf("mask B: %v", err)
	}
	phB := termPlaceholderRE.FindString(string(maskedB))
	if phB == "" || len(givenB) != 1 || givenB[0] != phB {
		t.Fatalf("unexpected B placeholder/given: ph=%q given=%v", phB, givenB)
	}

	typoA := miscopyPlaceholder(t, phA)
	typoB := miscopyPlaceholder(t, phB)

	// Same request: Given(givenA) restores miscopied A and rejects miscopied B.
	restoredA, countA := eng.RestoreResponseWithMeta(RequestMeta{
		Protocol: config.ProtocolClaude,
		Model:    "claude-test",
		Given:    givenA,
	}, "application/json", []byte(`{"reply":"a=`+typoA+` b=`+typoB+`"}`))
	if countA != 1 || !strings.Contains(string(restoredA), "a="+secretA) || strings.Contains(string(restoredA), secretB) {
		t.Fatalf("expected only same-request miscopied A restored: count=%d body=%s", countA, restoredA)
	}

	// Without Given: miscopied A is NOT restored.
	restoredNoGiven, countNoGiven := eng.RestoreResponseWithMeta(RequestMeta{
		Protocol: config.ProtocolClaude,
		Model:    "claude-test",
	}, "application/json", []byte(`{"reply":"a=`+typoA+`"}`))
	if countNoGiven != 0 || strings.Contains(string(restoredNoGiven), secretA) {
		t.Fatalf("expected miscopied placeholder ignored without Given: count=%d body=%s", countNoGiven, restoredNoGiven)
	}

	// Streaming SSE with Given(givenA) restores miscopied A and rejects miscopied B.
	buf := &restoreBuffer{header: http.Header{"Content-Type": {"text/event-stream"}}}
	sw := eng.NewStreamWriterForScope(buf, "", config.ProtocolClaude, "claude-test")
	sw.Given(givenA)
	chunk := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"a=" + typoA + " b=" + typoB + "\"}}\n\n"
	if _, err := sw.Write([]byte(chunk)); err != nil {
		t.Fatalf("stream write: %v", err)
	}
	sw.Finish()
	if !strings.Contains(buf.String(), "a="+secretA) || strings.Contains(buf.String(), secretB) {
		t.Fatalf("unexpected stream Given restore: %s", buf.String())
	}

	// ScopeIsolation: scopedStreamWriter filters unauthorized placeholders passed to Given.
	scopedCfg, err := config.Parse([]byte("words:\n  - " + secretA + "\n  - " + secretB + "\nscope_isolation: true\n"))
	if err != nil {
		t.Fatalf("parse scoped: %v", err)
	}
	scopedEng := New(scopedCfg)
	defer scopedEng.Close()
	_, scopedGivenA, err := scopedEng.MaskRequestWithGiven(context.Background(), RequestMeta{
		Protocol:    config.ProtocolClaude,
		Model:       "claude-test",
		CallerScope: "tenant-a",
	}, []byte(`{"text":"`+secretA+`"}`))
	if err != nil {
		t.Fatalf("scoped mask A: %v", err)
	}
	_, _, err = scopedEng.MaskRequestWithGiven(context.Background(), RequestMeta{
		Protocol:    config.ProtocolClaude,
		Model:       "claude-test",
		CallerScope: "tenant-b",
	}, []byte(`{"text":"`+secretB+`"}`))
	if err != nil {
		t.Fatalf("scoped mask B: %v", err)
	}
	// Tenant A restores its own miscopied placeholder.
	scopedOutA, scopedCntA := scopedEng.RestoreResponseWithMeta(RequestMeta{
		Protocol:    config.ProtocolClaude,
		Model:       "claude-test",
		CallerScope: "tenant-a",
		Given:       scopedGivenA,
	}, "application/json", []byte(`{"reply":"`+typoA+`"}`))
	if scopedCntA != 1 || !strings.Contains(string(scopedOutA), secretA) {
		t.Fatalf("expected scoped tenant-a to restore own miscopied placeholder: count=%d body=%s", scopedCntA, scopedOutA)
	}
	// Tenant B cannot restore Tenant A's miscopied placeholder even if scopedGivenA were supplied.
	scopedOutB, scopedCntB := scopedEng.RestoreResponseWithMeta(RequestMeta{
		Protocol:    config.ProtocolClaude,
		Model:       "claude-test",
		CallerScope: "tenant-b",
		Given:       scopedGivenA,
	}, "application/json", []byte(`{"reply":"`+typoA+`"}`))
	if scopedCntB != 0 || strings.Contains(string(scopedOutB), secretA) {
		t.Fatalf("scoped tenant-b leaked tenant-a via Given: count=%d body=%s", scopedCntB, scopedOutB)
	}
}

func TestRestoreKeepURLsForImageAndVideoProtocols(t *testing.T) {
	const secret = "SYNTHETIC-MEDIA-URL-SECRET-4910"
	for _, scopeIsolation := range []bool{false, true} {
		name := "unscoped"
		if scopeIsolation {
			name = "scoped"
		}
		t.Run(name, func(t *testing.T) {
			cfgYAML := "words:\n  - " + secret + "\n"
			if scopeIsolation {
				cfgYAML += "scope_isolation: true\n"
			}
			cfg, err := config.Parse([]byte(cfgYAML))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			eng := New(cfg)
			defer eng.Close()

			scope := ""
			if scopeIsolation {
				scope = "media-tenant"
			}
			masked, given, err := eng.MaskRequestWithGiven(context.Background(), RequestMeta{
				Protocol:    config.ProtocolOpenAIImage,
				Model:       "gpt-image-1",
				CallerScope: scope,
			}, []byte(`{"prompt":"draw `+secret+`"}`))
			if err != nil {
				t.Fatalf("mask: %v", err)
			}
			ph := termPlaceholderRE.FindString(string(masked))
			if ph == "" {
				t.Fatalf("expected placeholder, got %s", masked)
			}
			escapedPH := strings.ReplaceAll(ph, "_", "%5F")
			reply := []byte(`{"data":[{"url":"https://cdn.example/out.png?q=` + ph + `","video_url":"https://cdn.example/out.mp4?q=` + ph + `","revised_prompt":"draw ` + ph + `"}]}`)

			for _, proto := range []string{config.ProtocolOpenAIImage, config.ProtocolOpenAIVideo} {
				out, count := eng.RestoreResponseWithMeta(RequestMeta{
					Protocol:    proto,
					Model:       "gpt-image-1",
					CallerScope: scope,
					Given:       given,
				}, "application/json", reply)
				var decoded struct {
					Data []struct {
						URL           string `json:"url"`
						VideoURL      string `json:"video_url"`
						RevisedPrompt string `json:"revised_prompt"`
					} `json:"data"`
				}
				if err := json.Unmarshal(out, &decoded); err != nil || len(decoded.Data) != 1 {
					t.Fatalf("%s decode: err=%v out=%s", proto, err, out)
				}
				item := decoded.Data[0]
				if count != 1 || item.RevisedPrompt != "draw "+secret {
					t.Fatalf("%s expected revised_prompt restored (count=1): count=%d item=%+v", proto, count, item)
				}
				for _, u := range []string{item.URL, item.VideoURL} {
					if strings.Contains(u, secret) || !strings.Contains(u, escapedPH) {
						t.Fatalf("%s URL should stay un-restored with %%5F: %q", proto, u)
					}
				}
			}

			// Chat clients may fetch media automatically. Only the plain link and prompt are restored.
			chat := func(value string) string {
				return `{"data":[{"url":"https://cdn.example/out.png?q=` + ph + `","video_url":"https://cdn.example/out.mp4?q=` + ph + `","revised_prompt":"draw ` + value + `"}],"text":"https://example.org/?q=` + value + `"}`
			}
			want := chat(secret)
			for _, proto := range []string{config.ProtocolOpenAI, config.ProtocolClaude} {
				out, count := eng.RestoreResponseWithMeta(RequestMeta{
					Protocol:    proto,
					Model:       "gpt-4o",
					CallerScope: scope,
					Given:       given,
				}, "application/json", []byte(chat(ph)))
				if count != 2 || string(out) != want {
					t.Fatalf("%s chat restoration: count=%d out=%s, want %s", proto, count, out, want)
				}
			}
		})
	}
}
