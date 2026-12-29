package budget

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDefaultsWithoutFileDoNotWrite(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("APPDATA", root)
	path, err := DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "teda", "budget.json"); path != want {
		t.Fatalf("DefaultPath = %q, want %q", path, want)
	}
	store, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	settings, err := store.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if settings != (Settings{Currency: "USD", OutputTokens: DefaultOutputTokens}) {
		t.Fatalf("无文件默认值不符：%+v", settings)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("只读默认设置不得创建文件：%v", err)
	}
}

func TestSettingsValidationAndEstimate(t *testing.T) {
	base := Settings{Enabled: true, AutoSmall: true, Model: "reference", Currency: "CNY", InputRate: 300000, OutputRate: 600000, Limit: 615, OutputTokens: 1024}
	for _, tc := range []struct {
		name   string
		text   string
		tokens int
		amount int64
		small  bool
	}{
		{name: "ascii_round_up", text: "abcd", tokens: 1, amount: 615, small: true},
		{name: "cjk_each_rune", text: "中文", tokens: 2, amount: 615, small: true},
		{name: "above_limit", text: "中文字", tokens: 3, amount: 616, small: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quote, err := Estimate(base, tc.text)
			if err != nil {
				t.Fatal(err)
			}
			if !quote.Known || quote.InputTokens != tc.tokens || quote.OutputTokens != 1024 || quote.Amount != tc.amount || quote.AutoSmall != tc.small {
				t.Fatalf("报价不符：%+v", quote)
			}
		})
	}

	atLimit := base
	atLimit.Limit = 615
	quote, err := Estimate(atLimit, "中文")
	if err != nil || !quote.AutoSmall {
		t.Fatalf("等于阈值应免提醒：quote=%+v err=%v", quote, err)
	}
	belowLimit := base
	belowLimit.Limit = 614
	quote, err = Estimate(belowLimit, "中文")
	if err != nil || quote.AutoSmall {
		t.Fatalf("高于阈值不得免提醒：quote=%+v err=%v", quote, err)
	}

	disabled := base
	disabled.Enabled = false
	quote, err = Estimate(disabled, "中文")
	if err != nil || quote.AutoSmall {
		t.Fatalf("关闭预算时不得自动免提醒：quote=%+v err=%v", quote, err)
	}

	for _, mutate := range []func(*Settings){
		func(s *Settings) { s.InputRate = 0 },
		func(s *Settings) { s.OutputRate = 0 },
		func(s *Settings) { s.Model = "" },
		func(s *Settings) { s.Model = "   " },
		func(s *Settings) { s.Model = "\u3000 " },
	} {
		unknown := base
		unknown.AutoSmall = true
		mutate(&unknown)
		quote, err := Estimate(unknown, "中文")
		if err != nil {
			t.Fatal(err)
		}
		if quote.Known || quote.Amount != 0 || quote.AutoSmall {
			t.Fatalf("缺参考模型或单价时必须按未知报价：%+v", quote)
		}
	}

	invalid := []Settings{
		{Currency: "USD", OutputTokens: -1},
		{Currency: "USD", OutputTokens: 1, InputRate: -1},
		{Currency: "USD", OutputTokens: 1, OutputRate: -1},
		{Currency: "USD", OutputTokens: 1, Limit: -1},
		{Currency: "EUR", OutputTokens: 1},
		{Currency: "USD", OutputTokens: 1, Model: "bad\nmodel"},
		{Currency: "USD", OutputTokens: 1, Model: "bad\x00model"},
	}
	for _, settings := range invalid {
		if err := settings.Validate(); !errors.Is(err, ErrInvalidSettings) {
			t.Fatalf("非法设置应报 ErrInvalidSettings：%+v err=%v", settings, err)
		}
	}

	overflow := base
	overflow.InputRate = math.MaxInt64
	overflow.OutputRate = math.MaxInt64
	if _, err := Estimate(overflow, "中文"); !errors.Is(err, ErrOverflow) {
		t.Fatalf("溢出应报 ErrOverflow：%v", err)
	}
}

func TestStoreRevisionPersistenceAndNoChange(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "nested", "budget.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, err := store.Update(ctx, Settings{Enabled: true, Model: "reference", Currency: "CNY", InputRate: 300000, OutputRate: 600000, Limit: 1000000})
	if err != nil {
		t.Fatal(err)
	}
	if first.Revision != 1 || first.OutputTokens != DefaultOutputTokens {
		t.Fatalf("首次更新应使用默认输出长度并递增修订：%+v", first)
	}
	same, err := store.Update(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if same != first {
		t.Fatalf("同值更新不得改变设置：%+v", same)
	}
	stale := first
	stale.Model = "changed"
	stale.Revision = 0
	if _, err := store.Update(ctx, stale); !errors.Is(err, ErrRevisionMismatch) {
		t.Fatalf("旧修订不得覆盖：%v", err)
	}

	reopened, err := Open(store.path)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := reopened.Get(ctx)
	if err != nil || loaded != first {
		t.Fatalf("重新打开后设置不符：loaded=%+v err=%v", loaded, err)
	}
	stale.Revision = 0
	if _, err := reopened.Update(ctx, stale); !errors.Is(err, ErrRevisionMismatch) {
		t.Fatalf("重启后仍须验证修订：%v", err)
	}
}

func TestStoreConcurrentUpdatesAndReads(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "budget.json"))
	if err != nil {
		t.Fatal(err)
	}
	initial := Settings{Enabled: true, Model: "initial", Currency: "USD", InputRate: 1, OutputRate: 1, Limit: 1, OutputTokens: 8}
	current, err := store.Update(context.Background(), initial)
	if err != nil {
		t.Fatal(err)
	}

	var successes atomic.Int32
	var mismatches atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			next := current
			next.Model = "candidate"
			next.InputRate = int64(i + 2)
			result, err := store.Update(context.Background(), next)
			if err == nil {
				successes.Add(1)
				if result.Revision != current.Revision+1 {
					t.Errorf("并发更新修订不符：%+v", result)
				}
			} else if errors.Is(err, ErrRevisionMismatch) {
				mismatches.Add(1)
			} else {
				t.Errorf("并发更新失败：%v", err)
			}
		}(i)
	}
	wg.Wait()
	if successes.Load() != 1 || mismatches.Load() != 15 {
		t.Fatalf("同修订并发更新应只有一个成功：success=%d mismatch=%d", successes.Load(), mismatches.Load())
	}
	loaded, err := store.Get(context.Background())
	if err != nil || loaded.Revision != current.Revision+1 || loaded.Model != "candidate" {
		t.Fatalf("并发结果不符：loaded=%+v err=%v", loaded, err)
	}

	wg = sync.WaitGroup{}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := store.Get(context.Background()); err != nil {
					t.Errorf("原子替换期间读取失败：%v", err)
					return
				}
			}
		}()
	}
	for i := 0; i < 20; i++ {
		next, err := store.Get(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		next.OutputTokens++
		if _, err := store.Update(context.Background(), next); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
}

func TestStoreRejectsCorruptionAndCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "budget.json")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"enabled":true,"unknown":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(context.Background()); err == nil {
		t.Fatal("损坏或未知字段的设置不得被忽略")
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.Update(canceled, Default()); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消应返回 context.Canceled：%v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("取消更新不得改写设置文件")
	}
}
