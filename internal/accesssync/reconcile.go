// Package accesssync 把账号池的「账号离池」事件同步到接入配置：
//   - 显式 accounts 里已不存在的 UID 立即移除并落盘；
//   - 若该 key 还配置了显式 models，且剩余账号仍可探测，则按「剩余账号实际支持的
//     模型并集」裁剪 models（探测失败/无剩余账号时保留原配置，避免误删）；
//   - AllAccounts/AllModels 不做列表维护：它们天然覆盖当前及以后新增的账号/模型。
//
// 这里不做定时兜底：账号池已有 auths 目录监听（默认 5s），main 把离池回调接到本包。
package accesssync

import (
	"log"
	"sync"

	"wp/internal/accesskey"
	"wp/internal/auth"
	"wp/internal/pool"
	"wp/internal/upstream"
)

// PoolView 本包需要的账号池只读视图（*pool.Pool 直接满足）。
type PoolView interface {
	List() []pool.Status
	AuthByUID(uid string) *auth.Auth
}

// ModelProber 按账号探测其可用模型（*upstream.Client 直接满足）。
type ModelProber interface {
	FetchModels(*auth.Auth) ([]upstream.ModelInfo, error)
}

// Reconciler 接入配置与账号池的一致性协调器。
type Reconciler struct {
	Store  *accesskey.Store
	Pool   PoolView
	Prober ModelProber
	// AuthDir auths 目录。用于区分“账号文件已删除”与“token 过期/缺失但文件还在”：
	// 前者才从接入配置裁剪，后者保留配置由账号页 ⚠️ 提示处理。
	AuthDir string

	// modelMu 串行化模型探测：多个离池批次/账号删除并发时，避免同时打上游。
	modelMu sync.Mutex
}

// New 构造协调器。
func New(store *accesskey.Store, p PoolView, prober ModelProber, authDir string) *Reconciler {
	return &Reconciler{Store: store, Pool: p, Prober: prober, AuthDir: authDir}
}

// OnSynced 账号池与 auths 目录对齐完成后的幂等回调：按“文件是否仍存在”裁剪账号引用。
//
// 为什么需要它而不是只靠 OnRemoved：缺 token/文件-only 的账号本来就不在池里，
// 删掉文件不会触发 removed 事件；但这个 UID 可能仍被接入配置引用。OnSynced 每次都
// 核对文件集合，才能覆盖这种“池里没有、文件也没了”的删除。
func (r *Reconciler) OnSynced() {
	r.pruneAccounts()
}

// OnRemoved 账号池回调入口：账号裁剪同步执行（快），模型探测放到后台（可能慢，
// 不能阻塞 auths watcher 的下一轮目录扫描）。
func (r *Reconciler) OnRemoved(removed []pool.RemovedAccount) {
	keys := r.Store.List()
	affected := affectedModelKeys(keys, removed)
	r.pruneAccounts()
	if len(affected) == 0 || len(removed) == 0 {
		return
	}
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("WARN: [accesssync] 模型裁剪 panic: %v", rec)
			}
		}()
		r.PruneModels(affected)
	}()
}

// Reconcile 同步执行完整同步（账号裁剪 + 模型裁剪）。供启动/测试使用。
// removed 为空时只做“账号引用对齐”，不探测模型（启动不额外打上游）。
func (r *Reconciler) Reconcile(removed []pool.RemovedAccount) {
	keys := r.Store.List()
	affected := affectedModelKeys(keys, removed)
	r.pruneAccounts()
	if len(affected) > 0 && len(removed) > 0 {
		r.PruneModels(affected)
	}
}

// affectedModelKeys 找出「本次离池可能影响其显式模型可用性」的 key。
//
// AllAccounts key：只要离池账号与 key 同 realm 就可能影响；
// 显式 accounts key：只有离池 UID 确实在它的列表里才需要复核模型。
func affectedModelKeys(keys []accesskey.Key, removed []pool.RemovedAccount) map[string]bool {
	affected := map[string]bool{}
	if len(removed) == 0 {
		return affected
	}
	removedUID := make(map[string]bool, len(removed))
	removedRealm := make(map[string]bool, len(removed))
	for _, ra := range removed {
		removedUID[ra.UID] = true
		removedRealm[realmOf(ra.Realm)] = true
	}
	for _, k := range keys {
		if k.AllModels || len(k.Models) == 0 {
			continue
		}
		if k.AllAccounts {
			if removedRealm[realmOf(k.Realm)] {
				affected[k.ID] = true
			}
			continue
		}
		for _, uid := range k.Accounts {
			if removedUID[uid] {
				affected[k.ID] = true
				break
			}
		}
	}
	return affected
}

// pruneAccounts 把所有 key 的显式 accounts 对齐到“账号文件仍存在”的集合。
//
// 不能只看 Pool.List：token 过期/缺失但 auth 文件还在的账号会被 LoadDir 跳过，
// 却不应从接入配置里删掉（账号页会显示 ⚠️ 提示）。只有文件真的不存在才裁。
func (r *Reconciler) pruneAccounts() {
	valid := make(map[string]bool)
	for _, st := range r.Pool.List() {
		valid[st.UID] = true
	}
	fileUIDs := map[string]bool{}
	if r.AuthDir != "" {
		files, err := auth.UIDsWithFiles(r.AuthDir)
		if err != nil {
			// 目录读失败时不裁剪：宁可保留旧引用，也不能因为一次 IO 抖动把配置清空。
			log.Printf("WARN: [accesssync] 扫描 auths 目录失败，跳过本次账号裁剪: %v", err)
			return
		}
		fileUIDs = files
	}
	changed, err := r.Store.Prune(func(k accesskey.Key) (accesskey.Key, bool) {
		if k.AllAccounts {
			return k, false
		}
		filtered := make([]string, 0, len(k.Accounts))
		for _, uid := range k.Accounts {
			if valid[uid] || (r.AuthDir != "" && fileUIDs[uid]) {
				filtered = append(filtered, uid)
			}
		}
		if len(filtered) == len(k.Accounts) {
			return k, false
		}
		k.Accounts = filtered
		return k, true
	})
	if err != nil {
		log.Printf("WARN: [accesssync] 裁剪账号配置失败（保留原文件）: %v", err)
		return
	}
	for _, k := range changed {
		log.Printf("[accesssync] 接入 key %q 已移除失效账号引用，当前 accounts=%d（key 保持启用）",
			k.Name, len(k.Accounts))
	}
}

// PruneModels 按剩余账号实际探测结果裁剪显式模型。
//
// 保守策略：任一剩余账号探测失败、或剩余账号为 0，都保留原 models（无法确认就不删）；
// 只有所有剩余账号探测成功时，才把“没有任何账号支持”的模型移除。显式列表只删不补。
func (r *Reconciler) PruneModels(affected map[string]bool) {
	if len(affected) == 0 || r.Prober == nil {
		return
	}
	r.modelMu.Lock()
	defer r.modelMu.Unlock()

	statuses := r.Pool.List()
	realmUIDs := map[string][]string{}
	uidRealm := make(map[string]string, len(statuses))
	for _, st := range statuses {
		realm := realmOf(st.Realm)
		uidRealm[st.UID] = realm
		realmUIDs[realm] = append(realmUIDs[realm], st.UID)
	}

	keys := r.Store.List()
	removeByKey := map[string]map[string]bool{}
	// 同一次裁剪里多个 key 可能共享账号：每个账号只探测一次，避免重复打上游。
	type probeResult struct {
		models map[string]bool
		ok     bool
	}
	cache := map[string]probeResult{}
	for _, k := range keys {
		if !affected[k.ID] || k.AllModels || len(k.Models) == 0 {
			continue
		}
		realm := realmOf(k.Realm)
		remaining := make([]string, 0, len(k.Accounts))
		if k.AllAccounts {
			remaining = append(remaining, realmUIDs[realm]...)
		} else {
			for _, uid := range k.Accounts {
				if uidRealm[uid] == realm {
					remaining = append(remaining, uid)
				}
			}
		}
		if len(remaining) == 0 {
			log.Printf("[accesssync] key %q 无剩余账号，保留显式模型配置（无法确认能力）", k.Name)
			continue
		}
		union := map[string]bool{}
		probeOK := true
		for _, uid := range remaining {
			res, seen := cache[uid]
			if !seen {
				acct := r.Pool.AuthByUID(uid)
				if acct == nil {
					res = probeResult{ok: false}
				} else if infos, err := r.Prober.FetchModels(acct); err != nil {
					log.Printf("WARN: [accesssync] key %q 探测账号 %s 模型失败（保留模型配置）: %v", k.Name, uid, err)
					res = probeResult{ok: false}
				} else {
					models := make(map[string]bool, len(infos))
					for _, mi := range infos {
						_, bare := accesskey.SplitModel(mi.ID)
						models[bare] = true
					}
					res = probeResult{models: models, ok: true}
				}
				cache[uid] = res
			}
			if !res.ok {
				probeOK = false
				break
			}
			for m := range res.models {
				union[m] = true
			}
		}
		if !probeOK {
			continue
		}
		remove := map[string]bool{}
		for _, m := range k.Models {
			_, bare := accesskey.SplitModel(m)
			if !union[bare] {
				remove[m] = true
			}
		}
		if len(remove) > 0 {
			removeByKey[k.ID] = remove
		}
	}
	if len(removeByKey) == 0 {
		return
	}
	changed, err := r.Store.Prune(func(k accesskey.Key) (accesskey.Key, bool) {
		remove := removeByKey[k.ID]
		if len(remove) == 0 {
			return k, false
		}
		kept := make([]string, 0, len(k.Models))
		for _, m := range k.Models {
			if !remove[m] {
				kept = append(kept, m)
			}
		}
		if len(kept) == len(k.Models) {
			return k, false
		}
		k.Models = kept
		return k, true
	})
	if err != nil {
		log.Printf("WARN: [accesssync] 裁剪模型配置失败（保留原文件）: %v", err)
		return
	}
	for _, k := range changed {
		log.Printf("[accesssync] 接入 key %q 已按剩余账号能力裁剪模型，当前 models=%d（不自动补新模型）",
			k.Name, len(k.Models))
	}
}

func realmOf(realm string) string {
	if realm == "global" {
		return "global"
	}
	return "cn"
}
