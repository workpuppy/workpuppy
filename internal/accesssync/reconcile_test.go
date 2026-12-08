package accesssync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"wp/internal/accesskey"
	"wp/internal/auth"
	"wp/internal/pool"
	"wp/internal/upstream"
)

type fakePool struct {
	statuses []pool.Status
	auths    map[string]*auth.Auth
}

func (f *fakePool) List() []pool.Status { return f.statuses }
func (f *fakePool) AuthByUID(uid string) *auth.Auth {
	return f.auths[uid]
}

type fakeProber struct {
	models map[string][]string
	errors map[string]error
}

func (f *fakeProber) FetchModels(a *auth.Auth) ([]upstream.ModelInfo, error) {
	if err := f.errors[a.UID]; err != nil {
		return nil, err
	}
	out := make([]upstream.ModelInfo, 0, len(f.models[a.UID]))
	for _, id := range f.models[a.UID] {
		out = append(out, upstream.ModelInfo{ID: id})
	}
	return out, nil
}

func newStore(t *testing.T, inputs ...accesskey.Input) (*accesskey.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), accesskey.FileName)
	st := accesskey.New(path)
	for i, in := range inputs {
		if in.Secret == "" {
			in.Secret = fmt.Sprintf("sk-%032d", i)
		}
		if _, err := st.Create(in); err != nil {
			t.Fatalf("Create %q: %v", in.Name, err)
		}
	}
	return st, path
}

func reload(t *testing.T, path string) *accesskey.Store {
	t.Helper()
	st := accesskey.New(path)
	if err := st.Load(); err != nil {
		t.Fatal(err)
	}
	return st
}

// 账号离池：显式 accounts 只删不补；显式 models 按剩余账号实际支持并集裁剪；
// AllAccounts + 显式 models 同样按剩余账号裁剪；AllModels 不动模型列表。
func TestReconcileAccountsAndModels(t *testing.T) {
	st, path := newStore(t,
		accesskey.Input{Name: "explicit", Realm: "cn", Accounts: []string{"u1", "u2"}, Models: []string{"cn:a", "cn:b"}},
		accesskey.Input{Name: "all-accounts", Realm: "cn", AllAccounts: true, Models: []string{"cn:a", "cn:b"}},
		accesskey.Input{Name: "all-models", Realm: "cn", Accounts: []string{"u1"}, AllModels: true},
	)
	p := &fakePool{
		statuses: []pool.Status{{UID: "u2", Realm: "cn"}},
		auths:    map[string]*auth.Auth{"u2": {UID: "u2"}},
	}
	r := New(st, p, &fakeProber{models: map[string][]string{"u2": {"a", "c"}}}, "")
	r.Reconcile([]pool.RemovedAccount{{UID: "u1", Realm: "cn"}})

	keys := st.List()
	byName := map[string]accesskey.Key{}
	for _, k := range keys {
		byName[k.Name] = k
	}
	if got := byName["explicit"]; len(got.Accounts) != 1 || got.Accounts[0] != "u2" ||
		len(got.Models) != 1 || got.Models[0] != "cn:a" {
		t.Fatalf("explicit=%+v，want accounts=[u2] models=[cn:a]（b 应裁掉，c 不应自动补）", got)
	}
	if got := byName["all-accounts"]; !got.AllAccounts || len(got.Accounts) != 0 ||
		len(got.Models) != 1 || got.Models[0] != "cn:a" {
		t.Fatalf("all-accounts=%+v，want 全部账号 + models=[cn:a]", got)
	}
	if got := byName["all-models"]; !got.AllModels || len(got.Accounts) != 0 || len(got.Models) != 0 {
		t.Fatalf("all-models=%+v，want accounts=[] 且 AllModels 不动", got)
	}

	// 立即落盘：重新加载后仍是裁剪后的结果。
	re := reload(t, path)
	for _, k := range re.List() {
		if k.Name == "explicit" && (len(k.Models) != 1 || k.Models[0] != "cn:a") {
			t.Fatalf("reload explicit=%+v", k)
		}
	}
}

// 文件还在但缺 accessToken（不在池里）→ 不裁剪接入配置；文件真删除后才裁。
func TestReconcileKeepsFileWithoutToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workbuddy-u1.json")
	if err := os.WriteFile(path, []byte(`{"uid":"u1","nickname":"待重新接码"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := newStore(t, accesskey.Input{
		Name: "k", Realm: "cn", Accounts: []string{"u1"}, Models: []string{"cn:a"},
	})
	r := New(st, &fakePool{}, &fakeProber{}, dir)
	r.Reconcile(nil)
	if got := st.List()[0]; len(got.Accounts) != 1 || got.Accounts[0] != "u1" {
		t.Fatalf("缺 token 但文件存在不应裁剪: %+v", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	r.Reconcile(nil)
	if got := st.List()[0]; len(got.Accounts) != 0 {
		t.Fatalf("文件删除后应裁剪: %+v", got)
	}
}

// 探测失败：无法确认剩余账号能力，保留原 models（宁可不裁，不误删）。
func TestReconcileProbeFailureKeepsModels(t *testing.T) {
	st, _ := newStore(t, accesskey.Input{
		Name: "k", Realm: "cn", Accounts: []string{"u1", "u2"}, Models: []string{"cn:a", "cn:b"},
	})
	p := &fakePool{
		statuses: []pool.Status{{UID: "u2", Realm: "cn"}},
		auths:    map[string]*auth.Auth{"u2": {UID: "u2"}},
	}
	r := New(st, p, &fakeProber{errors: map[string]error{"u2": errors.New("upstream down")}}, "")
	r.Reconcile([]pool.RemovedAccount{{UID: "u1", Realm: "cn"}})
	got := st.List()[0]
	if len(got.Accounts) != 1 || len(got.Models) != 2 {
		t.Fatalf("probe failure should keep models: %+v", got)
	}
}

// 剩余账号为 0：保留显式 models（无法确认能力），key 保持启用但不可用。
func TestReconcileNoRemainingKeepsModels(t *testing.T) {
	st, _ := newStore(t, accesskey.Input{
		Name: "k", Realm: "cn", Accounts: []string{"u1"}, Models: []string{"cn:a"},
	})
	r := New(st, &fakePool{}, &fakeProber{}, "")
	r.Reconcile([]pool.RemovedAccount{{UID: "u1", Realm: "cn"}})
	got := st.List()[0]
	if len(got.Accounts) != 0 || len(got.Models) != 1 {
		t.Fatalf("no remaining should keep models: %+v", got)
	}
	if !got.Enabled {
		t.Fatal("key 应保持启用（不可用但不自动停用）")
	}
}

// 启动对齐（removed=nil）只清失效账号引用，不探测模型。
func TestReconcileStartupAccountsOnly(t *testing.T) {
	st, _ := newStore(t, accesskey.Input{
		Name: "k", Realm: "cn", Accounts: []string{"u1", "u9"}, Models: []string{"cn:a"},
	})
	p := &fakePool{statuses: []pool.Status{{UID: "u1", Realm: "cn"}}, auths: map[string]*auth.Auth{"u1": {UID: "u1"}}}
	prober := &fakeProber{models: map[string][]string{"u1": {"a"}}}
	r := New(st, p, prober, "")
	r.Reconcile(nil)
	got := st.List()[0]
	if len(got.Accounts) != 1 || got.Accounts[0] != "u1" || len(got.Models) != 1 {
		t.Fatalf("startup reconcile=%+v", got)
	}
}

func TestAffectedModelKeys(t *testing.T) {
	keys := []accesskey.Key{
		{ID: "a", Realm: "cn", Accounts: []string{"u1"}, Models: []string{"cn:m"}},
		{ID: "b", Realm: "global", AllAccounts: true, Models: []string{"global:m"}},
		{ID: "c", Realm: "cn", AllModels: true, Accounts: []string{"u1"}},
	}
	got := affectedModelKeys(keys, []pool.RemovedAccount{{UID: "u1", Realm: "cn"}})
	if !got["a"] || got["b"] || got["c"] {
		t.Fatalf("affected=%v", got)
	}
	got = affectedModelKeys(keys, []pool.RemovedAccount{{UID: "g1", Realm: "global"}})
	if !got["b"] || got["a"] || got["c"] {
		t.Fatalf("affected global=%v", got)
	}
}
