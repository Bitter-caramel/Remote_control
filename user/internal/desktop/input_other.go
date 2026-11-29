//go:build !windows

package desktop

import "remoteassist-user/protocol"

// 非 Windows 平台暂不支持远程键鼠注入（当前只实现 Windows 被控端）。
func injectInput(ev *protocol.RDInput) {}

func releaseAllInput() {}
