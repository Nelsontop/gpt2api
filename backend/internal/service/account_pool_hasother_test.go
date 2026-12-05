package service

import (
	"context"
	"testing"
	"time"

	"github.com/kleinai/backend/internal/model"
	"github.com/kleinai/backend/internal/repo"
)

// newHasOtherWhereTestPool 构造「新鲜桶 + 空 DB 的 repo」的池：loadedAt 为当前时间，
// getBucket 直接命中缓存桶，不会触发任何 SQL（与 TestHasOtherAccount 同构造方式）。
func newHasOtherWhereTestPool(items ...*model.Account) *AccountPool {
	p := NewAccountPool(repo.NewAccountRepo(nil), nil, time.Minute)
	p.buckets[model.ProviderGPT] = &providerBucket{loadedAt: time.Now(), items: items}
	return p
}

// HasOtherAccountWhere 在旧「按 ID 排除」的基础上叠加任务级 predicate，
// 让"是否还有其它可换账号"与 pickAccountForTask 的判定对齐（不再偏乐观）。
func TestHasOtherAccountWherePredicate(t *testing.T) {
	// 固定样本：ID / 状态 / 认证方式各覆盖一种。
	enabledOAuth := &model.Account{ID: 7, Status: model.AccountStatusEnabled, AuthType: model.AuthTypeOAuth}
	enabledAPIKey := &model.Account{ID: 8, Status: model.AccountStatusEnabled, AuthType: model.AuthTypeAPIKey}
	brokenOAuth := &model.Account{ID: 9, Status: model.AccountStatusBroken, AuthType: model.AuthTypeOAuth}
	enabledOAuthOther := &model.Account{ID: 10, Status: model.AccountStatusEnabled, AuthType: model.AuthTypeOAuth}

	// 直接解引用 acc 的 predicate：若实现先把 nil 传进来就会 panic，用来锁 nil 跳过顺序。
	isEnabled := func(acc *model.Account) bool { return acc.Status == model.AccountStatusEnabled }
	isOAuth := func(acc *model.Account) bool { return acc.AuthType == model.AuthTypeOAuth }

	var nilPool *AccountPool

	cases := []struct {
		name      string
		pool      *AccountPool
		excludeID uint64
		predicate func(*model.Account) bool
		want      bool
	}{
		{"predicate hit on other account", newHasOtherWhereTestPool(enabledOAuth, enabledOAuthOther), 7, isEnabled, true},
		{"predicate only matches the excluded account", newHasOtherWhereTestPool(enabledOAuth, enabledAPIKey), 7, isOAuth, false},
		{"predicate misses all entries", newHasOtherWhereTestPool(enabledAPIKey), 7, isOAuth, false},
		{"predicate misses single non-excluded entry", newHasOtherWhereTestPool(brokenOAuth), 7, isEnabled, false},
		{"exclude id is the only entry", newHasOtherWhereTestPool(enabledOAuth), 7, isEnabled, false},
		{"predicate skips broken entry and hits healthy one", newHasOtherWhereTestPool(brokenOAuth, enabledOAuthOther), 7, isEnabled, true},
		{"empty bucket", newHasOtherWhereTestPool(), 7, isEnabled, false},
		{"bucket with nil entries only", newHasOtherWhereTestPool(nil, nil), 7, isEnabled, false},
		{"nil entry mixed with a hit", newHasOtherWhereTestPool(nil, enabledOAuthOther, nil), 7, isEnabled, true},
		{"nil pool receiver", nilPool, 7, isEnabled, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.pool.HasOtherAccountWhere(context.Background(), model.ProviderGPT, c.excludeID, c.predicate); got != c.want {
				t.Fatalf("HasOtherAccountWhere(provider=%s, exclude=%d) = %v, want %v",
					model.ProviderGPT, c.excludeID, got, c.want)
			}
		})
	}
}

// predicate == nil 必须与旧 HasOtherAccount 完全等价（旧用例 TestHasOtherAccount 锁住旧行为，
// 这里逐例对比两条路径，锁住"委托后语义不变"）。
func TestHasOtherAccountWhereNilPredicateMatchesLegacy(t *testing.T) {
	pools := []*AccountPool{
		newHasOtherWhereTestPool(),
		newHasOtherWhereTestPool(&model.Account{ID: 7}),
		newHasOtherWhereTestPool(&model.Account{ID: 7}, &model.Account{ID: 8}),
		newHasOtherWhereTestPool(nil),
		newHasOtherWhereTestPool(nil, &model.Account{ID: 7}, nil),
	}
	excludes := []uint64{0, 7, 8, 99}
	for i, p := range pools {
		for _, exclude := range excludes {
			legacy := p.HasOtherAccount(context.Background(), model.ProviderGPT, exclude)
			withNil := p.HasOtherAccountWhere(context.Background(), model.ProviderGPT, exclude, nil)
			if legacy != withNil {
				t.Fatalf("pool[%d] exclude=%d: HasOtherAccount=%v, HasOtherAccountWhere(nil)=%v",
					i, exclude, legacy, withNil)
			}
		}
	}
}

// predicate 只应收到「非 nil 且不是 excludeID」的账号：避免调用方 predicate 里
// 额外做 nil 判断，也避免把当前账号重复喂给任务级判定。
func TestHasOtherAccountWherePredicateOnlySeesCandidates(t *testing.T) {
	pool := newHasOtherWhereTestPool(
		nil,
		&model.Account{ID: 7, Status: model.AccountStatusEnabled},
		&model.Account{ID: 8, Status: model.AccountStatusEnabled},
		nil,
	)
	var seen []uint64
	hit := pool.HasOtherAccountWhere(context.Background(), model.ProviderGPT, 7, func(acc *model.Account) bool {
		if acc == nil {
			t.Fatalf("predicate received nil account")
		}
		seen = append(seen, acc.ID)
		return false
	})
	if hit {
		t.Fatalf("HasOtherAccountWhere = true, want false (predicate always false)")
	}
	if len(seen) != 1 || seen[0] != 8 {
		t.Fatalf("predicate saw ids %v, want [8] (exclude 7, skip nil)", seen)
	}
}
