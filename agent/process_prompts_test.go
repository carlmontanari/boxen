package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	boxenprofile "github.com/carlmontanari/boxen/profile"
	scrapligocli "github.com/scrapli/scrapligo/v2/cli"
	scrapligooptions "github.com/scrapli/scrapligo/v2/options"
)

func TestPromptCallbackDelays(t *testing.T) {
	const (
		retryDelay = 40 * time.Millisecond
		onceDelay  = 80 * time.Millisecond
		doneDelay  = 60 * time.Millisecond
	)

	a, peer := openPromptTestConsole(t)
	done, _ := runPromptTestStep(t, a, "5s", []boxenprofile.Prompt{
		{
			Prompt:   boxenprofile.Contains{Contains: "login:"},
			Response: "admin",
		},
		{
			Prompt:     boxenprofile.Contains{Contains: "not ready"},
			Response:   "\r",
			SendReturn: new(false),
			DelayAfter: new(retryDelay.String()),
		},
		{
			Prompt:     boxenprofile.Contains{Contains: "password:"},
			Response:   "secret",
			Hidden:     true,
			Once:       true,
			DelayAfter: new(onceDelay.String()),
		},
		{
			Prompt:     boxenprofile.Contains{Contains: "ready>"},
			Response:   "done",
			Completes:  true,
			DelayAfter: new(doneDelay.String()),
		},
	})

	writePromptTestOutput(t, peer, "login:\r\n")
	readPromptTestResponse(t, peer, "admin")
	writePromptTestOutput(t, peer, "admin")
	readPromptTestResponse(t, peer, "\r")

	// Send each new prompt only after seeing the full response to the previous one.
	// In particular, the final prompt is emitted only once, during the previous delay.
	start := time.Now()
	writePromptTestOutput(t, peer, "not ready\r\n")
	readPromptTestResponse(t, peer, "\r")

	second := time.Now()
	writePromptTestOutput(t, peer, "not ready\r\n")
	readPromptTestResponse(t, peer, "\r")
	checkPromptTestDelay(t, start, retryDelay)

	password := time.Now()
	writePromptTestOutput(t, peer, "password:\r\n")
	readPromptTestResponse(t, peer, "secret\r")
	checkPromptTestDelay(t, second, retryDelay)

	writePromptTestOutput(t, peer, "password:\r\nready>\r\n")
	readPromptTestResponse(t, peer, "done")
	// a non-hidden response waits for its echo before the return character is sent
	writePromptTestOutput(t, peer, "done")
	readPromptTestResponse(t, peer, "\r")
	checkPromptTestDelay(t, password, onceDelay)

	err := <-done
	if err != nil {
		t.Fatal(err)
	}
	checkPromptTestDelay(t, password, onceDelay+doneDelay)
}

func TestPromptDelayInterrupted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout string
		want    error
		raw     bool
	}{
		{name: "canceled", timeout: "5s", want: context.Canceled},
		{name: "step timeout", timeout: "350ms", want: context.DeadlineExceeded},
		{
			name:    "raw write before timeout",
			timeout: "350ms",
			want:    context.DeadlineExceeded,
			raw:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, peer := openPromptTestConsole(t)
			p := boxenprofile.Prompt{
				Prompt:     boxenprofile.Contains{Contains: "ready>"},
				Response:   "done",
				Hidden:     true,
				Completes:  true,
				DelayAfter: new("2s"),
			}
			wantResponse := "done\r"
			if tc.raw {
				p.Response = "\r"
				p.SendReturn = new(false)
				wantResponse = "\r"
			}

			done, cancel := runPromptTestStep(t, a, tc.timeout, []boxenprofile.Prompt{p})
			writePromptTestOutput(t, peer, "ready>\r\n")
			if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			readPromptTestResponse(t, peer, wantResponse)

			start := time.Now()
			if errors.Is(tc.want, context.Canceled) {
				cancel()
			}

			if err := <-done; !errors.Is(err, tc.want) {
				t.Fatalf("got %v; want %v", err, tc.want)
			}

			if time.Since(start) >= 1500*time.Millisecond {
				t.Fatal("the delay did not stop promptly")
			}
		})
	}
}

func openPromptTestConsole(t *testing.T) (*Agent, net.Conn) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	var opening sync.WaitGroup
	defer func() {
		cancel()
		opening.Wait()
	}()

	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()

	addr, ok := l.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("expected a TCP listener, got %T", l.Addr())
	}

	if err := l.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	c, err := scrapligocli.NewCli(addr.IP.String(),
		scrapligooptions.WithDefinitionFileOrName("../build/scrapligo_definition.yaml"),
		scrapligooptions.WithPort(addr.AddrPort().Port()),
		scrapligooptions.WithTransportTelnet(),
		scrapligooptions.WithBypassInSessionAuth(),
		scrapligooptions.WithReturnChar("\r"),
	)
	if err != nil {
		t.Fatal(err)
	}

	var openErr error
	opening.Go(func() {
		_, openErr = c.Open(ctx)
	})

	peer, err := l.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })

	if err := peer.SetDeadline(time.Now().Add(6 * time.Second)); err != nil {
		t.Fatal(err)
	}

	// The client needs a first byte to end Telnet negotiation, then matches the initial prompt.
	writePromptTestOutput(t, peer, "console>")
	opening.Wait()
	if openErr != nil {
		t.Fatal(openErr)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		_, _ = c.Close(ctx)
	})
	readPromptTestResponse(t, peer, "\r")

	a := NewAgent(slog.LevelError)
	a.conn = c
	a.readConsoleChunk = func() ([]byte, error) { return c.Read() }
	a.f = boxenprofile.NewFormatters("", "", "", "", a.p, false)

	return a, peer
}

func runPromptTestStep(
	t *testing.T,
	a *Agent,
	timeout string,
	prompts []boxenprofile.Prompt,
) (<-chan error, context.CancelFunc) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	var wg sync.WaitGroup
	wg.Go(func() {
		done <- a.processStepPrompts(ctx, &boxenprofile.Step{
			Type:    boxenprofile.StepTypePrompts,
			Prompts: boxenprofile.StepPrompts{Timeout: timeout, Prompts: prompts},
		})
	})
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	return done, cancel
}

func writePromptTestOutput(t *testing.T, peer net.Conn, s string) {
	t.Helper()

	if _, err := io.WriteString(peer, s); err != nil {
		t.Fatal(err)
	}
}

func readPromptTestResponse(t *testing.T, peer net.Conn, want string) {
	t.Helper()

	got := make([]byte, len(want))
	if _, err := io.ReadFull(peer, got); err != nil {
		t.Fatal(err)
	}

	if string(got) != want {
		t.Fatalf("response = %q; want %q", got, want)
	}
}

func checkPromptTestDelay(t *testing.T, start time.Time, want time.Duration) {
	t.Helper()

	if elapsed := time.Since(start); elapsed < want {
		t.Fatalf("elapsed = %v; want at least %v", elapsed, want)
	}
}
