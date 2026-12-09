//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

const (
	// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = (DPI_AWARENESS_CONTEXT)-4
	dpiAwarenessContextPerMonitorAwareV2 = ^uintptr(3)
	processPerMonitorDPIAwareness        = 2

	wmSetIcon   = 0x0080
	iconSmall   = 0
	iconBig     = 1
	imageIcon   = 1
	lrDefaultSz = 0x00000040
	lrShared    = 0x00008000

	dwmwaUseImmersiveDarkMode = 20
)

var (
	user32DLL   = syscall.NewLazyDLL("user32.dll")
	shcoreDLL   = syscall.NewLazyDLL("shcore.dll")
	kernel32DLL = syscall.NewLazyDLL("kernel32.dll")
	dwmapiDLL   = syscall.NewLazyDLL("dwmapi.dll")

	procSetProcessDpiAwarenessContext = user32DLL.NewProc("SetProcessDpiAwarenessContext")
	procSetProcessDPIAware            = user32DLL.NewProc("SetProcessDPIAware")
	procSetProcessDpiAwareness        = shcoreDLL.NewProc("SetProcessDpiAwareness")
	procGetModuleHandleW              = kernel32DLL.NewProc("GetModuleHandleW")
	procLoadImageW                    = user32DLL.NewProc("LoadImageW")
	procSendMessageW                  = user32DLL.NewProc("SendMessageW")
	procDwmSetWindowAttribute         = dwmapiDLL.NewProc("DwmSetWindowAttribute")
)

// enableHighDPI enables Windows Per-Monitor V2 DPI awareness BEFORE creating WebView2,
// preventing blurry DWM bitmap scaling on 125% / 150% / 200% / 4K Windows displays.
func enableHighDPI() {
	if err := procSetProcessDpiAwarenessContext.Find(); err == nil {
		if r, _, _ := procSetProcessDpiAwarenessContext.Call(dpiAwarenessContextPerMonitorAwareV2); r != 0 {
			return
		}
	}
	if err := procSetProcessDpiAwareness.Find(); err == nil {
		if r, _, _ := procSetProcessDpiAwareness.Call(processPerMonitorDPIAwareness); r == 0 {
			return
		}
	}
	if err := procSetProcessDPIAware.Find(); err == nil {
		_, _, _ = procSetProcessDPIAware.Call()
	}
}

// applyNativeWindowChrome sets the embedded high-res app icon on the titlebar & taskbar
// and enables Windows 11 native dark titlebar styling.
func applyNativeWindowChrome(hwnd unsafe.Pointer) {
	if hwnd == nil {
		return
	}
	h := uintptr(hwnd)

	// Enable Windows 11 / Windows 10 dark title bar
	if err := procDwmSetWindowAttribute.Find(); err == nil {
		dark := int32(1)
		_, _, _ = procDwmSetWindowAttribute.Call(
			h,
			uintptr(dwmwaUseImmersiveDarkMode),
			uintptr(unsafe.Pointer(&dark)),
			unsafe.Sizeof(dark),
		)
	}

	// Load embedded APP icon (resource name "APP" from winres.json) for titlebar & taskbar
	hInst, _, _ := procGetModuleHandleW.Call(0)
	if hInst == 0 {
		return
	}
	appNamePtr, err := syscall.UTF16PtrFromString("APP")
	if err != nil {
		return
	}

	bigIcon, _, _ := procLoadImageW.Call(
		hInst,
		uintptr(unsafe.Pointer(appNamePtr)),
		imageIcon,
		48,
		48,
		lrShared,
	)
	smallIcon, _, _ := procLoadImageW.Call(
		hInst,
		uintptr(unsafe.Pointer(appNamePtr)),
		imageIcon,
		16,
		16,
		lrShared,
	)
	if bigIcon == 0 {
		bigIcon, _, _ = procLoadImageW.Call(hInst, uintptr(unsafe.Pointer(appNamePtr)), imageIcon, 0, 0, lrDefaultSz|lrShared)
	}
	if bigIcon != 0 {
		_, _, _ = procSendMessageW.Call(h, wmSetIcon, iconBig, bigIcon)
	}
	if smallIcon != 0 {
		_, _, _ = procSendMessageW.Call(h, wmSetIcon, iconSmall, smallIcon)
	} else if bigIcon != 0 {
		_, _, _ = procSendMessageW.Call(h, wmSetIcon, iconSmall, bigIcon)
	}
}
