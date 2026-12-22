package main

import (
	"slices"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// 老配置（无 cn 段）必须保留内置 CN chat / CLI base，零回归。
func TestCNChatBaseDefaultKeepsBuiltin(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	up := upstream.New()
	wantCN, wantChat := up.ChatBaseCN, up.ChatBaseCNChat
	applyCNChatBase(up, cfg)
	if up.ChatBaseCN != wantCN || up.ChatBaseCNChat != wantChat {
		t.Fatalf("ChatBaseCN=%q ChatBaseCNChat=%q want builtin %q / %q",
			up.ChatBaseCN, up.ChatBaseCNChat, wantCN, wantChat)
	}
}

func TestCNChatBaseOverride(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"cn":{"chat_base":"https://www.workbuddy.cn"}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	up := upstream.New()
	cli := up.ChatBaseCN
	applyCNChatBase(up, cfg)
	if up.ChatBaseCNChat != "https://www.workbuddy.cn" {
		t.Fatalf("ChatBaseCNChat=%q want override", up.ChatBaseCNChat)
	}
	// refresh / CLI 上报/差旅等非 chat 接口绝不能被 cn.chat_base 带走。
	if up.ChatBaseCN != cli {
		t.Fatalf("ChatBaseCN=%q want untouched %q", up.ChatBaseCN, cli)
	}
	// global base 不受 cn 覆盖影响。
	if up.ChatBaseGlobal != "" {
		t.Fatalf("ChatBaseGlobal=%q want untouched", up.ChatBaseGlobal)
	}
}

// cn.chat_base 只在装配期生效，面板保存后须提示重启。
func TestCNChatBaseRequiresRestart(t *testing.T) {
	cfg := Default()
	if !slices.Contains(restartRequiredFields(cfg), "cn.chat_base") {
		t.Fatal("cn.chat_base missing from restart-required fields")
	}
}
