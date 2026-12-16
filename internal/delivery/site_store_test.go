package delivery

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"HA-Cupbearer/internal/models"
)

func TestSiteStoreRoundtripAndKeyPersistence(t *testing.T) {
	dir := t.TempDir()
	store, err := NewSiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	st := &SiteState{
		SiteID: "docs", Manager: "aapanel", Server: "apache",
		DeliveryID: "d-1", InstallRoot: "/www/wwwroot/docs",
		PrimaryDomain: "docs.example.com", Generation: 1, UpdatedAt: time.Now(),
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load("docs")
	if err != nil || got == nil {
		t.Fatalf("load = %v, %v", got, err)
	}
	if got.InstallRoot != st.InstallRoot || got.SchemaVersion != SiteStateSchemaVersion {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}
	// 重开存储必须复用同一把密钥（换钥等于丢掉全部托管登记）。
	reopened, err := NewSiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Load("docs"); err != nil {
		t.Fatalf("reopen must verify with the persisted key: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, "hmac.key"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestSiteStoreTamperDetected(t *testing.T) {
	dir := t.TempDir()
	store, err := NewSiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(&SiteState{SiteID: "docs", InstallRoot: "/www/wwwroot/docs"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "docs.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Payload string `json:"payload"`
		MAC     string `json:"mac"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	payload, err := base64.StdEncoding.DecodeString(file.Payload)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(payload), "/www/wwwroot/docs", "/www/wwwroot/evil", 1)
	file.Payload = base64.StdEncoding.EncodeToString([]byte(tampered))
	out, _ := json.Marshal(file)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load("docs"); err == nil || !strings.Contains(err.Error(), "integrity") {
		t.Fatalf("tampered state must fail loudly, got %v", err)
	}
	// 列表同样显式失败，绝不静默跳过。
	if _, err := store.List(); err == nil {
		t.Fatal("list must surface the corrupted state")
	}
}

func TestSiteStoreMissingAndMalformed(t *testing.T) {
	store, err := NewSiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Load("absent")
	if err != nil || st != nil {
		t.Fatalf("missing state = %v, %v; want nil, nil", st, err)
	}
	if _, err := store.Load("../escape"); err == nil {
		t.Fatal("path-shaped site id must be rejected")
	}
	if err := store.Save(&SiteState{SiteID: "a/b"}); err == nil {
		t.Fatal("path-shaped site id must be rejected on save")
	}
}

func TestSiteStoreListSorted(t *testing.T) {
	store, err := NewSiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"zeta", "alpha", "mid"} {
		if err := store.Save(&SiteState{SiteID: id}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := store.List()
	if err != nil || len(list) != 3 {
		t.Fatalf("list = %v, %v", list, err)
	}
	if list[0].SiteID != "alpha" || list[1].SiteID != "mid" || list[2].SiteID != "zeta" {
		t.Fatalf("list not sorted: %v %v %v", list[0].SiteID, list[1].SiteID, list[2].SiteID)
	}
}

func TestSitePolicyDecisions(t *testing.T) {
	p, err := newSitePolicy([]models.SiteRule{
		{Name: "docs-auto", ServiceID: "docs", Intent: "present", Decision: RuleAutoApply},
		{Name: "retire-approval", Intent: "retire", Decision: RulePreviewPendingApproval},
		{Name: "register", ContentSource: "producer", Decision: RuleRegisterOnly},
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		in       sitePolicyInput
		decision string
		rule     string
		allowed  bool
	}{
		{sitePolicyInput{ServiceID: "docs", Intent: "present"}, DecisionApply, "docs-auto", true},
		{sitePolicyInput{ServiceID: "other", Intent: "retire"}, DecisionWait, "retire-approval", true},
		{sitePolicyInput{ServiceID: "other", Intent: "present", ContentSource: "producer"}, DecisionRegisterOnly, "register", true},
		{sitePolicyInput{ServiceID: "other", Intent: "present", ContentSource: "grail"}, "", "", false},
	}
	for _, tc := range cases {
		decision, rule, allowed := p.decide(tc.in)
		if decision != tc.decision || rule != tc.rule || allowed != tc.allowed {
			t.Fatalf("decide(%+v) = %q,%q,%v; want %q,%q,%v", tc.in, decision, rule, allowed, tc.decision, tc.rule, tc.allowed)
		}
	}
}

func TestSitePolicyRejectsUnknownDecision(t *testing.T) {
	if _, err := newSitePolicy([]models.SiteRule{{Name: "bad", Decision: "yolo"}}); err == nil {
		t.Fatal("unknown decision must be rejected at construction")
	}
	if _, err := newSitePolicy([]models.SiteRule{{Decision: RuleAutoApply}}); err == nil {
		t.Fatal("unnamed rule must be rejected")
	}
}
