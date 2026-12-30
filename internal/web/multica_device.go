package web

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxDeviceNameRunes = 64

// DeviceNamePreview describes one pending device-name change before it is
// applied. The device name is the value passed to `multica daemon start
// --device-name`; changing it requires a daemon restart to take effect.
type DeviceNamePreview struct {
	Old             string `json:"old"`
	New             string `json:"new"`
	Changed         bool   `json:"changed"`
	RestartRequired bool   `json:"restart_required"`
}

// normalizeDeviceName trims and validates a Web-entered device name. Only
// letters/digits plus '.', '_' and '-' are accepted so the value is safe for
// the CLI argument, the systemd environment file and plain-text status output.
func normalizeDeviceName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errors.New("设备名称不能为空。")
	}
	if utf8.RuneCountInString(name) > maxDeviceNameRunes {
		return "", errors.New("设备名称最多 64 个字符。")
	}
	for index, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.' {
			if index == 0 && !(unicode.IsLetter(r) || unicode.IsDigit(r)) {
				return "", errors.New("设备名称需以中文、字母或数字开头，仅支持中文、字母、数字以及 . _ -。")
			}
			continue
		}
		return "", errors.New("设备名称仅支持中文、字母、数字以及 . _ -，不能包含空格或符号。")
	}
	return name, nil
}

// validateRuntimeDeviceName accepts an empty override (use the startup
// default) or the exact normalized form persisted in state.json.
func validateRuntimeDeviceName(name string) error {
	if name == "" {
		return nil
	}
	normalized, err := normalizeDeviceName(name)
	if err != nil {
		return err
	}
	if normalized != name {
		return errors.New("runtime device name is not normalized")
	}
	return nil
}

func (c *RuntimeController) deviceNameForSnapshot(snapshot State) string {
	if name := strings.TrimSpace(snapshot.Runtime.DeviceName); name != "" {
		return name
	}
	if name := strings.TrimSpace(c.cfg.DeviceName); name != "" {
		return name
	}
	return defaultDeviceNameFor(c.cfg.NativeMode)
}

func deviceNameConfirmPayload(name string) string {
	return "d=" + name
}

func (c *RuntimeController) previewDeviceNameChange(snapshot State, raw string) (DeviceNamePreview, error) {
	name, err := normalizeDeviceName(raw)
	if err != nil {
		return DeviceNamePreview{}, err
	}
	old := c.deviceNameForSnapshot(snapshot)
	if old == name {
		return DeviceNamePreview{}, errors.New("设备名称未变化。")
	}
	return DeviceNamePreview{Old: old, New: name, Changed: true}, nil
}

// persistDeviceName stores the validated override in state.json using the
// revision captured for the confirm token, so a concurrent connection or
// runtime change forces reconfirmation.
func (c *RuntimeController) persistDeviceName(snapshot State, raw string) error {
	name, err := normalizeDeviceName(raw)
	if err != nil {
		return err
	}
	return c.store.UpdateWithKeyIfRevision(snapshot.Revision, func(_ []byte, st *State) error {
		st.Runtime.DeviceName = name
		return nil
	})
}

// applyDeviceName updates the runner and restarts an owned running daemon so
// the new --device-name takes effect. Callers already hold opMu.
func (c *RuntimeController) applyDeviceName(name string) error {
	c.daemon.SetDeviceName(name)
	if !c.daemon.NeedsStop() {
		return nil
	}
	return c.restartDaemonOwnedLocked()
}
