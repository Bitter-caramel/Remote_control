//go:build !windows

package desktop

import "errors"

// captureAudioLoop 非 Windows 平台暂不支持系统声音采集。
func captureAudioLoop(s Sender, stop <-chan struct{}) error {
	return errors.New("远程桌面声音目前仅支持 Windows 被控端")
}
