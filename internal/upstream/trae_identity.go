// trae_identity.go TRAE raw_chat v2 对话端点的设备身份派生。
//
// 背景（实测 + Ebony-Vinyl/dsh-our-free-model#1169/#1178）：
//   - 旧端点 /api/agent/v3/llm_utils_chat（0.1.52）在任何设备头形态下均返回
//     HTTP 200 + SSE code=4011（伪装成限流）；
//   - 新端点 /api/ide/v2/llm_raw_chat（3.4.28）只接受 15 位纯数字 X-Device-Id
//     与 64 位小写 hex X-Machine-Id；用登录/签到的 16 位数字 deviceId + 32 位
//     hex machineId 仍会 4011，换成派生值则通过身份校验并返回完整生成流。
//
// 派生算法对齐 dsh-our-free-model vendor/channel-pack/src/trae.ts 的
// deriveDeviceId15 / seededStream / traeChatMachineId，保证同一 uid 每次登录、
// 每轮对话都得到稳定且互异的设备身份。签到 ug 头与 Work 通道保持原有凭据值。
package upstream

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// traeChatIdentitySeed 对话设备身份的确定性种子：优先 uid；缺 uid 时退回
// (machineId, deviceId) 的稳定序列化，保证无 uid 的旧凭据也有固定身份。
func traeChatIdentitySeed(a *auth.Auth) string {
	if a == nil {
		return ""
	}
	uid := strings.TrimSpace(a.UID)
	if uid != "" {
		return uid
	}
	return fmt.Sprintf("[%q,%q]", strings.TrimSpace(a.MachineID), strings.TrimSpace(a.DeviceID))
}

// seededStream SHA-256 确定性伪随机字节流：
// SHA256(utf8(salt:seed) ++ counterBE32)，counter 从 0 递增至取满 nbytes。
func seededStream(seed, salt string, nbytes int) []byte {
	prefix := salt + ":" + seed
	out := make([]byte, 0, nbytes)
	var counter uint32
	for len(out) < nbytes {
		h := sha256.New()
		_, _ = h.Write([]byte(prefix))
		var buf [4]byte
		binary.BigEndian.PutUint32(buf[:], counter)
		_, _ = h.Write(buf[:])
		sum := h.Sum(nil)
		for _, b := range sum {
			out = append(out, b)
			if len(out) >= nbytes {
				break
			}
		}
		counter++
	}
	return out[:nbytes]
}

// deriveDeviceID15 由种子确定性派生 15 位纯数字设备号（每字节 mod 10）。
func deriveDeviceID15(seed string) string {
	bs := seededStream(seed, "devid", 15)
	var sb strings.Builder
	sb.Grow(15)
	for _, b := range bs {
		sb.WriteByte(byte('0' + b%10))
	}
	return sb.String()
}

// isTraeChatDeviceID 判断凭据里的 deviceId 是否已是 raw_chat v2 接受的形态
// （15 位纯数字）。
func isTraeChatDeviceID(s string) bool {
	if len(s) != 15 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isHex64Lower 判断是否为 64 位小写十六进制。
func isHex64Lower(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// traeChatDeviceID 返回 raw_chat v2 请求应发送的 X-Device-Id：
// 已是 15 位纯数字则原样保留，否则按 uid 确定性派生。
func traeChatDeviceID(a *auth.Auth) string {
	if a == nil {
		return ""
	}
	raw := strings.TrimSpace(a.DeviceID)
	if isTraeChatDeviceID(raw) {
		return raw
	}
	return deriveDeviceID15(traeChatIdentitySeed(a))
}

// traeChatMachineID 返回 raw_chat v2 请求应发送的 X-Machine-Id：
// 已是 64 位小写 hex 则原样保留，否则由 uid 派生固定 64 位 hex。
func traeChatMachineID(a *auth.Auth) string {
	if a == nil {
		return ""
	}
	raw := strings.ToLower(strings.TrimSpace(a.MachineID))
	if isHex64Lower(raw) {
		return raw
	}
	sum := sha256.Sum256([]byte("trae-chat-machine:" + traeChatIdentitySeed(a)))
	return fmt.Sprintf("%x", sum)
}
