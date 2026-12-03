package hook

import "testing"

func TestResolveQwenWorkWindowsVersion(t *testing.T) {
	const running = `C:\Users\test-user\AppData\Local\Programs\QwenWorkCN\2.1.0-26111906\QwenWorkCN.exe`
	const oldRegistryVersion = "1.2.5"

	tests := []struct {
		name    string
		images  []string
		want    string
		wantReg bool
	}{
		{"versioned deployment", []string{running}, "2.1.0", false},
		{"mixed case", []string{`c:\apps\QwenWorkcn\2.1.0-26111906\QWENWORKCN.EXE`}, "2.1.0", false},
		{"long-path prefix", []string{`\\?\` + running}, "2.1.0", false},
		{"same version across processes", []string{running, running, `D:\QwenWorkCN\2.1.0-26111907\QwenWorkCN.exe`}, "2.1.0", false},
		{"conflicting versions", []string{running, `C:\Apps\QwenWorkCN\2.2.0-26111906\QwenWorkCN.exe`}, oldRegistryVersion, true},
		{"helper executable", []string{`C:\Apps\QwenWorkCN\2.1.0-26111906\qwenworkhelper.exe`}, oldRegistryVersion, true},
		{"unverified product directory", []string{`C:\Apps\QwenWork\2.1.0-26111906\QwenWorkCN.exe`}, oldRegistryVersion, true},
		{"unexpected deployment directory", []string{`C:\Apps\QwenWorkCN\2.1.0-beta\QwenWorkCN.exe`}, oldRegistryVersion, true},
		{"legacy deployment", []string{`C:\Apps\QwenWorkCN\QwenWorkCN.exe`}, oldRegistryVersion, true},
		{"relative executable path", []string{`QwenWorkCN\2.1.0-26111906\QwenWorkCN.exe`}, oldRegistryVersion, true},
		{"no matching process", nil, oldRegistryVersion, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registryReads := 0
			version := resolveQwenWorkWindowsVersion(tt.images, func() string {
				registryReads++
				return oldRegistryVersion
			})
			if version != tt.want {
				t.Errorf("version = %q, want %q", version, tt.want)
			}
			wantReads := 0
			if tt.wantReg {
				wantReads = 1
			}
			if registryReads != wantReads {
				t.Errorf("registry reads = %d, want %d", registryReads, wantReads)
			}
		})
	}
}
