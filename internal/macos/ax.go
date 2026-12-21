//go:build darwin

package macos

import "github.com/ebitengine/purego"

// Accessibility: another app's interface, as an assistive tool reads and
// presses it. It needs the Accessibility permission (AXIsProcessTrusted).
var (
	axCreateApplication    func(pid int32) uintptr
	axCopyAttributeValue   func(element, attribute uintptr, value *uintptr) int32
	axSetAttributeValue    func(element, attribute, value uintptr) int32
	axPerformAction        func(element, action uintptr) int32
	axSetMessagingTimeout  func(element uintptr, seconds float32) int32
	cfRetain               func(ref uintptr) uintptr
	cfArrayGetTypeID       func() uintptr
	cfArrayGetCount        func(array uintptr) int
	cfArrayGetValueAtIndex func(array uintptr, index int) uintptr
	cfBooleanTrue          uintptr
	cfBooleanFalse         uintptr
)

func init() {
	cf := load("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation")
	for name, fn := range map[string]any{
		"CFRetain":               &cfRetain,
		"CFArrayGetTypeID":       &cfArrayGetTypeID,
		"CFArrayGetCount":        &cfArrayGetCount,
		"CFArrayGetValueAtIndex": &cfArrayGetValueAtIndex,
	} {
		purego.RegisterLibFunc(fn, cf, name)
	}
	cfBooleanTrue = *(*uintptr)(symbol(cf, "kCFBooleanTrue"))
	cfBooleanFalse = *(*uintptr)(symbol(cf, "kCFBooleanFalse"))

	services := load("/System/Library/Frameworks/ApplicationServices.framework/ApplicationServices")
	for name, fn := range map[string]any{
		"AXUIElementCreateApplication":   &axCreateApplication,
		"AXUIElementCopyAttributeValue":  &axCopyAttributeValue,
		"AXUIElementSetAttributeValue":   &axSetAttributeValue,
		"AXUIElementPerformAction":       &axPerformAction,
		"AXUIElementSetMessagingTimeout": &axSetMessagingTimeout,
	} {
		purego.RegisterLibFunc(fn, services, name)
	}
}

// UI is an element of another app's interface: the app itself, a window, a
// button. Whoever gets one releases it.
type UI uintptr

// AppUI is the interface of the app a process runs. An app that does not
// answer within the timeout reads as having nothing.
func AppUI(pid int, timeout float32) UI {
	app := axCreateApplication(int32(pid))
	if app != 0 {
		axSetMessagingTimeout(app, timeout)
	}
	return UI(app)
}

// Release lets go of an element.
func (e UI) Release() {
	if e != 0 {
		CFRelease(uintptr(e))
	}
}

// copy reads an attribute; the caller releases what it gets.
func (e UI) copy(attribute string) uintptr {
	name := String(attribute)
	defer CFRelease(name)
	var value uintptr
	if axCopyAttributeValue(uintptr(e), name, &value) != 0 {
		return 0
	}
	return value
}

// Text reads an attribute that is text, such as AXRole, or "".
func (e UI) Text(attribute string) string {
	value := e.copy(attribute)
	if value == 0 {
		return ""
	}
	defer CFRelease(value)
	text, _ := GoString(value)
	return text
}

// list reads an attribute that is a list, and has each member seen to
// before the list is let go.
func (e UI) list(attribute string, each func(member uintptr)) {
	value := e.copy(attribute)
	if value == 0 {
		return
	}
	defer CFRelease(value)
	if cfGetTypeID(value) != cfArrayGetTypeID() {
		return
	}
	for i := range cfArrayGetCount(value) {
		each(cfArrayGetValueAtIndex(value, i))
	}
}

// Texts reads an attribute that lists text, such as AXDOMClassList.
func (e UI) Texts(attribute string) []string {
	var texts []string
	e.list(attribute, func(member uintptr) {
		if text, ok := GoString(member); ok {
			texts = append(texts, text)
		}
	})
	return texts
}

// Elements reads an attribute that lists elements, such as AXChildren. The
// caller releases each.
func (e UI) Elements(attribute string) []UI {
	var elements []UI
	e.list(attribute, func(member uintptr) {
		elements = append(elements, UI(cfRetain(member)))
	})
	return elements
}

// Set turns an attribute on or off, and reports whether the app took it.
func (e UI) Set(attribute string, on bool) bool {
	name := String(attribute)
	defer CFRelease(name)
	value := cfBooleanFalse
	if on {
		value = cfBooleanTrue
	}
	return axSetAttributeValue(uintptr(e), name, value) == 0
}

// Press presses an element, as a click does, and reports whether the app
// took it.
func (e UI) Press() bool {
	action := String("AXPress")
	defer CFRelease(action)
	return axPerformAction(uintptr(e), action) == 0
}
