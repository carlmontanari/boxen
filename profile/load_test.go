package profile

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	boxenassets "github.com/carlmontanari/boxen/assets"
	boxenconstants "github.com/carlmontanari/boxen/constants"
)

const minimalProfile = `name: test
virtualMachine:
  memory: 1024
  serialPortCount: 1
  nicType: virtio-net-pci
  nicCount: 1
  nicPerBus: 26
packaging:
  process:
    - type: readUntil
      readUntil:
        timeout: 1m
        until:
          contains: "login:"
run:
  process:
    - type: wait
      wait:
        duration: 1s
`

func TestEmbeddedProfilesLoad(t *testing.T) {
	entries, err := boxenassets.Assets.ReadDir("profiles")
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		extension := filepath.Ext(entry.Name())
		if entry.IsDir() || (extension != ".yaml" && extension != ".yml") {
			continue
		}

		t.Run(entry.Name(), func(t *testing.T) {
			b, err := boxenassets.Assets.ReadFile("profiles/" + entry.Name())
			if err != nil {
				t.Fatal(err)
			}

			if _, err := Load(b); err != nil {
				t.Fatalf("embedded profile does not load: %v", err)
			}
		})
	}
}

func TestLoadMinimalProfile(t *testing.T) {
	p, err := Load([]byte(minimalProfile))
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(
		p.Run.GetStartupConfigFiles(),
		[]string{boxenconstants.StartupConfigFilePath},
	) {
		t.Fatalf("unexpected default startup config files %v", p.Run.GetStartupConfigFiles())
	}
}

func TestLoadSendReturn(t *testing.T) {
	data := `name: test
virtualMachine:
  memory: 1024
  serialPortCount: 1
  nicType: virtio-net-pci
  nicCount: 1
  nicPerBus: 26
packaging:
  process:
    - type: prompts
      prompts:
        timeout: 1m
        prompts:
          - prompt:
              contains: "Booting in"
            response: q
            sendReturn: false
          - prompt:
              contains: "login:"
            response: admin
    - type: write
      write:
        content: stop
        sendReturn: false
run:
  process:
    - type: wait
      wait:
        duration: 1s
`

	p, err := Load([]byte(data))
	if err != nil {
		t.Fatal(err)
	}

	prompts := p.Packaging.Process[0].Prompts.Prompts

	if prompts[0].SendReturn == nil || *prompts[0].SendReturn {
		t.Fatal("sendReturn false should parse as false")
	}

	// an omitted sendReturn stays nil; the agent treats nil as true
	if prompts[1].SendReturn != nil {
		t.Fatal("omitted sendReturn should be nil")
	}

	w := p.Packaging.Process[1].Write
	if w.SendReturn == nil || *w.SendReturn {
		t.Fatal("sendReturn false should parse as false")
	}
}

func TestLoadPromptDelayAfter(t *testing.T) {
	const promptStep = `    - type: prompts
      prompts:
        timeout: 1m
        prompts:
          - prompt:
              contains: "login:"
            response: admin
`

	for _, tc := range []struct {
		name    string
		yaml    string
		want    time.Duration
		invalid bool
	}{
		{name: "omitted"},
		{name: "zero", yaml: "0s"},
		{name: "positive", yaml: "30s", want: 30 * time.Second},
		{name: "invalid", yaml: "soon", invalid: true},
		{name: "negative", yaml: "-1s", invalid: true},
		{name: "empty", yaml: `""`, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := promptStep
			if tc.yaml != "" {
				step += "            delayAfter: " + tc.yaml + "\n"
			}

			data := strings.Replace(minimalProfile, "    - type: readUntil", step+
				"    - type: readUntil", 1)

			p, err := Load([]byte(data))
			if tc.invalid {
				const field = "packaging.process[0]: prompts.prompts[0].delayAfter"
				if err == nil || !strings.Contains(err.Error(), field) {
					t.Fatalf("expected validation error for %s, got %v", field, err)
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			got, err := p.Packaging.Process[0].Prompts.Prompts[0].DelayAfterDuration()
			if err != nil || got != tc.want {
				t.Fatalf("delay = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestLoadRejectsUnknownKeys(t *testing.T) {
	data := strings.Replace(
		minimalProfile,
		"  memory: 1024\n",
		"  memory: 1024\n  emulate: max\n",
		1,
	)

	_, err := Load([]byte(data))
	if err == nil || !strings.Contains(err.Error(), "emulate") {
		t.Fatalf("expected unknown key error naming emulate, got %v", err)
	}
}

func TestValidateReportsProblems(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(p *Profile)
		want   string
	}{
		{
			name:   "missing name",
			mutate: func(p *Profile) { p.Name = "" },
			want:   "name is required",
		},
		{
			name:   "missing memory",
			mutate: func(p *Profile) { p.VirtualMachine.Memory = 0 },
			want:   "virtualMachine.memory is required",
		},
		{
			name:   "missing serial port",
			mutate: func(p *Profile) { p.VirtualMachine.SerialPortCount = 0 },
			want:   "serialPortCount",
		},
		{
			name:   "nics without bus size",
			mutate: func(p *Profile) { p.VirtualMachine.NicPerBus = 0 },
			want:   "nicPerBus",
		},
		{
			name: "unknown step type",
			mutate: func(p *Profile) {
				p.Run.Process = append(p.Run.Process, Step{Type: "type"})
			},
			want: `run.process[1]: unknown step type "type"`,
		},
		{
			name: "bad duration",
			mutate: func(p *Profile) {
				p.Run.Process[0].Wait.Duration = "soon"
			},
			want: "run.process[0]: wait.duration",
		},
		{
			name: "write without content",
			mutate: func(p *Profile) {
				p.Run.ConfigProcess = []Step{{Type: StepTypeWrite}}
			},
			want: "run.configProcess[0]: write requires content",
		},
		{
			name: "bad pattern",
			mutate: func(p *Profile) {
				p.Packaging.Process[0].ReadUntil.Until = Contains{ContainsPattern: "("}
			},
			want: "packaging.process[0]: readUntil.until",
		},
		{
			name: "capture outside save",
			mutate: func(p *Profile) {
				p.Run.Process = []Step{{Type: StepTypeCapture, Capture: validCapture()}}
			},
			want: "run.process[0]: capture steps are only supported in run.saveProcess",
		},
		{
			name: "capture without end",
			mutate: func(p *Profile) {
				c := validCapture()
				c.End = Contains{}

				p.Run.SaveProcess = []Step{{Type: StepTypeCapture, Capture: c}}
			},
			want: "run.saveProcess[0]: capture.end",
		},
		{
			name: "capture with unknown decode",
			mutate: func(p *Profile) {
				c := validCapture()
				c.Decode = "hex"

				p.Run.SaveProcess = []Step{{Type: StepTypeCapture, Capture: c}}
			},
			want: "capture.decode",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			p, err := Load([]byte(minimalProfile))
			if err != nil {
				t.Fatal(err)
			}

			test.mutate(p)

			err = p.Validate()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected error containing %q, got %v", test.want, err)
			}
		})
	}
}

func TestValidateAcceptsCaptureInSaveProcess(t *testing.T) {
	p, err := Load([]byte(minimalProfile))
	if err != nil {
		t.Fatal(err)
	}

	p.Run.SaveProcess = []Step{{Type: StepTypeCapture, Capture: validCapture()}}

	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
}

func validCapture() StepCapture {
	return StepCapture{
		Timeout: "1m",
		Command: "show running-config",
		End:     Contains{ContainsPattern: `(?m)^\S+#$`},
	}
}

func TestContainsFind(t *testing.T) {
	for _, test := range []struct {
		name     string
		contains Contains
		input    string
		want     []int
	}{
		{"literal", Contains{Contains: "END"}, "a\nEND\n", []int{2, 5}},
		{"pattern", Contains{ContainsPattern: `(?m)^r1#$`}, "x\nr1#", []int{2, 5}},
		{"no match", Contains{Contains: "END"}, "abc", nil},
		{"rejected", Contains{Contains: "END", NotContains: "error"}, "error END", nil},
		{"literal preferred", Contains{Contains: "b", ContainsPattern: "a"}, "ab", []int{1, 2}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := test.contains.Find([]byte(test.input))
			if err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(got, test.want) {
				t.Fatalf("got %v, want %v", got, test.want)
			}
		})
	}
}

func TestCumulusRunLoginAnyHostname(t *testing.T) {
	b, err := boxenassets.Assets.ReadFile("profiles/nvidia_cumulusvx.yaml")
	if err != nil {
		t.Fatal(err)
	}

	p, err := Load(b)
	if err != nil {
		t.Fatal(err)
	}

	// a restarted node shows its own hostname instead of the factory one
	for _, console := range []string{
		"\r\nDebian GNU/Linux 12 cumulus ttyS0\r\n\r\ncumulus login: ",
		"\r\nDebian GNU/Linux 12 leaf1 ttyS0\r\n\r\nleaf1 login: \r\n",
	} {
		got, err := p.Run.Process[0].ReadUntil.Until.Check([]byte(console))
		if err != nil || !got {
			t.Fatalf("login prompt in %q not matched: %v, %v", console, got, err)
		}
	}
}
