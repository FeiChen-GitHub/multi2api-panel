package upstream

import (
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

func TestTraeChatIdentityDerived(t *testing.T) {
	a := &auth.Auth{
		UID:       "1360566216837739",
		DeviceID:  "7719796695698925",                 // 登录/签到的 16 位数字，raw_chat v2 不接受
		MachineID: "45413fcd543c382dc6290dbfc9e78d26", // 32 位 hex，raw_chat v2 不接受
	}
	wantDev := "115610347429448"
	wantMach := "f6a760fc30a3cd359019465daa2ffae9623ddf48c7c9ee231d63ac2330b19fc1"
	if got := traeChatDeviceID(a); got != wantDev {
		t.Fatalf("traeChatDeviceID = %q, want %q", got, wantDev)
	}
	if got := traeChatMachineID(a); got != wantMach {
		t.Fatalf("traeChatMachineID = %q, want %q", got, wantMach)
	}
	// 同一 uid 稳定，不同 uid 互异。
	if traeChatDeviceID(a) != traeChatDeviceID(a) || traeChatMachineID(a) != traeChatMachineID(a) {
		t.Fatal("derived identity not stable")
	}
	b := &auth.Auth{UID: "1593662018953219", DeviceID: a.DeviceID, MachineID: a.MachineID}
	if traeChatDeviceID(b) == wantDev || traeChatMachineID(b) == wantMach {
		t.Fatal("derived identity should differ across uids")
	}
}

func TestTraeChatIdentityKeepsValidShape(t *testing.T) {
	dev := "123456789012345"
	mach := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	a := &auth.Auth{UID: "u1", DeviceID: dev, MachineID: mach}
	if got := traeChatDeviceID(a); got != dev {
		t.Fatalf("valid deviceId overwritten: %q", got)
	}
	if got := traeChatMachineID(a); got != mach {
		t.Fatalf("valid machineId overwritten: %q", got)
	}
}
