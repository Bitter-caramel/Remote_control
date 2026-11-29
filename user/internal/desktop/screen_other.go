//go:build !windows

package desktop

import "errors"

// newScreenCapturer 非 Windows 平台暂不支持抓屏（当前只实现 Windows 被控端）。
func newScreenCapturer(o Options) (capturer, error) {
	return nil, errors.New("远程桌面画面目前仅支持 Windows 被控端")
}
