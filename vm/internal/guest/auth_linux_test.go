package guest

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// ghStub records each gh invocation in $HOME/calls, the token given to
// "auth login" in $HOME/token, and any credential variable it inherited in
// $HOME/leaked. A stored token is modelled by $HOME/stored.
const ghStub = `
echo "$*" >>"$HOME/calls"
if [ -n "${GH_TOKEN+set}${GITHUB_TOKEN+set}${GH_DEBUG+set}" ]; then echo "$*" >>"$HOME/leaked"; fi
case "$1 $2" in
  "auth token") test -e "$HOME/stored" ;;
  "auth login") cat >"$HOME/token"; exit "${LOGIN_STATUS:-0}" ;;
  "auth setup-git") exit "${SETUP_GIT_STATUS:-0}" ;;
  *) exit 64 ;;
esac`

const (
	ghTokenCall = "auth token --hostname github.com\n"
	ghLoginCall = "auth login --hostname github.com --git-protocol https --with-token\n"
	ghSetupCall = "auth setup-git --hostname github.com\n"
	ghDone      = "GitHub credentials configured for HTTPS Git in this guest.\n"
)

// setStdin makes data the guest's standard input, as a pipe from the host would.
func setStdin(t *testing.T, g *guest, data string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdin")
	put(t, path, data, 0600)
	in, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := in.Close(); err != nil {
			t.Error(err)
		}
	})
	g.in = in
}

func TestAuthPreconditions(t *testing.T) {
	t.Run("refuses root", func(t *testing.T) {
		g, _, _ := sampleGuest(t)
		stub(t, g, "gh", ghStub)
		g.euid = 0
		if err := g.auth(t.Context()); err == nil || !strings.Contains(err.Error(), "not root") {
			t.Errorf("auth as root = %v; want a refusal", err)
		}
		if _, err := os.Stat(filepath.Join(g.home, "calls")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("gh ran as root: %v", err)
		}
	})
	t.Run("gh missing", func(t *testing.T) {
		g, _, _ := sampleGuest(t)
		g = g.withEnv("PATH=" + filepath.Join(g.home, "bin"))
		if err := g.auth(t.Context()); err == nil || !strings.Contains(err.Error(), "gh is missing") {
			t.Errorf("auth without gh = %v; want a missing-gh error", err)
		}
	})
}

func TestAuthTokenSources(t *testing.T) {
	for _, tc := range []struct {
		name, stdin string
		env         []string
		stored      bool
		wantToken   string
		wantCalls   string
		wantErrOut  string
	}{
		{
			name:       "stored token skips login",
			stdin:      "ghp_ignored\n",
			env:        []string{"GH_TOKEN=ghp_env"},
			stored:     true,
			wantCalls:  ghTokenCall + ghSetupCall,
			wantErrOut: ghDone,
		},
		{
			name:       "piped token",
			stdin:      "ghp_piped\n",
			wantToken:  "ghp_piped",
			wantCalls:  ghTokenCall + ghLoginCall + ghSetupCall,
			wantErrOut: ghDone,
		},
		{
			name:       "whitespace removed",
			stdin:      " \tghp_ab cd\r\nef\u00a0gh\n\n",
			wantToken:  "ghp_abcdefgh",
			wantCalls:  ghTokenCall + ghLoginCall + ghSetupCall,
			wantErrOut: ghDone,
		},
		{
			name:       "piped token outranks environment",
			stdin:      "ghp_piped",
			env:        []string{"GH_TOKEN=ghp_env", "GITHUB_TOKEN=ghp_actions"},
			wantToken:  "ghp_piped",
			wantCalls:  ghTokenCall + ghLoginCall + ghSetupCall,
			wantErrOut: ghDone,
		},
		{
			name:       "GH_TOKEN fallback",
			env:        []string{"GH_TOKEN=ghp_env", "GITHUB_TOKEN=ghp_actions", "GH_DEBUG=api"},
			wantToken:  "ghp_env",
			wantCalls:  ghTokenCall + ghLoginCall + ghSetupCall,
			wantErrOut: ghDone,
		},
		{
			name:       "GITHUB_TOKEN fallback",
			stdin:      "\n\n",
			env:        []string{"GITHUB_TOKEN=ghp_actions"},
			wantToken:  "ghp_actions",
			wantCalls:  ghTokenCall + ghLoginCall + ghSetupCall,
			wantErrOut: ghDone,
		},
		{
			name:       "empty input skips login",
			wantCalls:  ghTokenCall,
			wantErrOut: "Skipped GitHub login.\n",
		},
		{
			name:       "blank input skips login",
			stdin:      " \t\n",
			wantCalls:  ghTokenCall,
			wantErrOut: "Skipped GitHub login.\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stdout, stderr := sampleGuest(t)
			stub(t, g, "gh", ghStub)
			if tc.stored {
				put(t, filepath.Join(g.home, "stored"), "", 0600)
			}
			if tc.stdin != "" {
				setStdin(t, g, tc.stdin)
			}
			g = g.withEnv(tc.env...)
			if err := g.auth(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := read(t, filepath.Join(g.home, "calls")); got != tc.wantCalls {
				t.Errorf("gh calls = %q; want %q", got, tc.wantCalls)
			}
			token, err := os.ReadFile(filepath.Join(g.home, "token"))
			if tc.wantToken == "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("gh auth login ran with token %q (%v); want no login", token, err)
				}
			} else if err != nil || string(token) != tc.wantToken {
				t.Errorf("token on gh stdin = %q, %v; want %q", token, err, tc.wantToken)
			}
			if leaked, err := os.ReadFile(filepath.Join(g.home, "leaked")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("gh inherited shell credentials in: %q (%v)", leaked, err)
			}
			if stderr.String() != tc.wantErrOut {
				t.Errorf("stderr = %q; want %q", stderr.String(), tc.wantErrOut)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q; want nothing", stdout.String())
			}
		})
	}
}

func TestAuthReportsGHFailure(t *testing.T) {
	for _, tc := range []struct {
		name, env, wantPrefix, wantCalls string
	}{
		{"login", "LOGIN_STATUS=4", "gh auth login: ", ghTokenCall + ghLoginCall},
		{"setup-git", "SETUP_GIT_STATUS=4", "gh: ", ghTokenCall + ghLoginCall + ghSetupCall},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, stderr := sampleGuest(t)
			stub(t, g, "gh", ghStub)
			setStdin(t, g, "ghp_piped\n")
			err := g.withEnv(tc.env).auth(t.Context())
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 4 || !strings.HasPrefix(err.Error(), tc.wantPrefix) {
				t.Fatalf("auth error = %v; want %sexit status 4", err, tc.wantPrefix)
			}
			if got := read(t, filepath.Join(g.home, "calls")); got != tc.wantCalls {
				t.Errorf("gh calls = %q; want %q", got, tc.wantCalls)
			}
			if strings.Contains(stderr.String(), "configured") {
				t.Errorf("failure reported success: %q", stderr.String())
			}
		})
	}
}

func TestAuthRestoresUmask(t *testing.T) {
	g, _, _ := sampleGuest(t)
	stub(t, g, "gh", `if [ "$2" = login ]; then umask >"$HOME/umask"; fi`+ghStub)
	setStdin(t, g, "ghp_piped\n")
	const before = 0027
	defer syscall.Umask(syscall.Umask(before))
	if err := g.auth(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(g.home, "umask")); got != "0077\n" {
		t.Errorf("gh ran with umask %q; want 0077 so stored credentials stay private", got)
	}
	if got := syscall.Umask(before); got != before {
		t.Errorf("umask after auth = %#o; want %#o restored", got, before)
	}
}

// openPTY returns both ends of a new pseudo-terminal, or skips the test where none is available.
func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminal available: %v", err)
	}
	t.Cleanup(func() {
		if err := master.Close(); err != nil {
			t.Error(err)
		}
	})
	var unlock, number int32
	for _, req := range []struct {
		op  uintptr
		arg *int32
	}{{syscall.TIOCSPTLCK, &unlock}, {syscall.TIOCGPTN, &number}} {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), req.op, uintptr(unsafe.Pointer(req.arg))); errno != 0 {
			t.Skipf("cannot set up a pseudo-terminal: %v", errno)
		}
	}
	slave, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("cannot open the pseudo-terminal: %v", err)
	}
	t.Cleanup(func() {
		if err := slave.Close(); err != nil {
			t.Error(err)
		}
	})
	return master, slave
}

func echoEnabled(t *testing.T, tty *os.File) bool {
	t.Helper()
	var attr syscall.Termios
	if err := termios(tty, syscall.TCGETS, &attr); err != nil {
		t.Fatal(err)
	}
	return attr.Lflag&syscall.ECHO != 0
}

// promptWatcher collects prompt output and reports when the prompt text has been written.
type promptWatcher struct {
	mu      sync.Mutex
	text    strings.Builder
	shown   chan struct{}
	visible bool
}

func newPromptWatcher() *promptWatcher { return &promptWatcher{shown: make(chan struct{})} }

func (w *promptWatcher) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.text.Write(data)
	if !w.visible && strings.Contains(w.text.String(), "Paste a GitHub PAT") {
		w.visible = true
		close(w.shown)
	}
	return len(data), nil
}

func (w *promptWatcher) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.text.String()
}

type promptResult struct {
	token string
	err   error
}

// startPrompt runs prompt in the background and waits until it is asking for input.
func startPrompt(t *testing.T, w *promptWatcher, prompt func() (string, error)) <-chan promptResult {
	t.Helper()
	done := make(chan promptResult, 1)
	go func() {
		token, err := prompt()
		done <- promptResult{token, err}
	}()
	select {
	case <-w.shown:
	case result := <-done:
		t.Fatalf("returned %q, %v before prompting", result.token, result.err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the token prompt")
	}
	return done
}

func awaitPrompt(t *testing.T, done <-chan promptResult) promptResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the token prompt to return")
		return promptResult{}
	}
}

func TestGuestTokenPromptHidesInput(t *testing.T) {
	master, slave := openPTY(t)
	g, _, _ := sampleGuest(t)
	watcher := newPromptWatcher()
	g.in, g.errOut = slave, watcher
	if !echoEnabled(t, slave) {
		t.Fatal("new pseudo-terminal does not echo; cannot observe the prompt hiding input")
	}

	done := startPrompt(t, watcher, g.guestToken)
	if echoEnabled(t, slave) {
		t.Error("terminal echoes while the token prompt waits")
	}
	if _, err := master.WriteString("ghp_typed\n"); err != nil {
		t.Fatal(err)
	}
	result := awaitPrompt(t, done)
	if result.err != nil || result.token != "ghp_typed\n" {
		t.Errorf("guestToken = %q, %v; want the typed line", result.token, result.err)
	}
	if !echoEnabled(t, slave) {
		t.Error("terminal echo not restored after the prompt")
	}
	if got, want := watcher.String(), "Paste a GitHub PAT for this VM (Enter to skip): \n"; got != want {
		t.Errorf("prompt output = %q; want %q", got, want)
	}
}

func TestGuestTokenOnTerminalPrefersEnvironment(t *testing.T) {
	_, slave := openPTY(t)
	for _, tc := range []struct {
		name string
		env  []string
		want string
	}{
		{"GH_TOKEN", []string{"GH_TOKEN=ghp_env", "GITHUB_TOKEN=ghp_actions"}, "ghp_env"},
		{"GITHUB_TOKEN", []string{"GITHUB_TOKEN=ghp_actions"}, "ghp_actions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, _, stderr := sampleGuest(t)
			g.in = slave
			if got, err := g.withEnv(tc.env...).guestToken(); err != nil || got != tc.want {
				t.Errorf("guestToken = %q, %v; want %q", got, err, tc.want)
			}
			if stderr.Len() != 0 {
				t.Errorf("prompted despite an environment token: %q", stderr.String())
			}
		})
	}
}

func TestPromptTokenSignalRestoresEcho(t *testing.T) {
	for _, tc := range []struct {
		name   string
		signal syscall.Signal
		check  func(error) bool
	}{
		{"interrupt", syscall.SIGINT, func(err error) bool { return err == errLoginInterrupted }},
		{"terminate", syscall.SIGTERM, func(err error) bool {
			return err != nil && !errors.Is(err, errLoginInterrupted) && err.Error() == "guest login interrupted: terminated"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			master, slave := openPTY(t)
			g, _, _ := sampleGuest(t)
			watcher := newPromptWatcher()
			g.in, g.errOut = slave, watcher
			var attr syscall.Termios
			if err := termios(slave, syscall.TCGETS, &attr); err != nil {
				t.Fatal(err)
			}
			if attr.Lflag&syscall.ECHO == 0 {
				t.Fatal("new pseudo-terminal does not echo")
			}

			// The prompt is printed after signal.Notify, so the signal cannot kill the test.
			done := startPrompt(t, watcher, func() (string, error) { return g.promptToken(attr) })
			if echoEnabled(t, slave) {
				t.Error("terminal echoes while the token prompt waits")
			}
			if err := syscall.Kill(os.Getpid(), tc.signal); err != nil {
				t.Fatal(err)
			}
			result := awaitPrompt(t, done)
			if result.token != "" || !tc.check(result.err) {
				t.Errorf("promptToken = %q, %v", result.token, result.err)
			}
			if !echoEnabled(t, slave) {
				t.Error("terminal echo not restored after the signal")
			}
			if !strings.HasSuffix(watcher.String(), "\n") {
				t.Errorf("prompt line not finished: %q", watcher.String())
			}
			// Release the abandoned reader so the terminal can be closed.
			if _, err := master.WriteString("\n"); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestAuthInterruptedPromptExitsWith130(t *testing.T) {
	master, slave := openPTY(t)
	g, _, _ := sampleGuest(t)
	stub(t, g, "gh", ghStub)
	watcher := newPromptWatcher()
	g.in, g.errOut = slave, watcher

	status := make(chan int, 1)
	done := startPrompt(t, watcher, func() (string, error) {
		status <- run(t.Context(), []string{"/usr/local/bin/gh-auth-setup"}, g)
		return "", nil
	})
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	awaitPrompt(t, done)
	if got := <-status; got != 130 {
		t.Errorf("exit status = %d; want 130", got)
	}
	if !echoEnabled(t, slave) {
		t.Error("terminal echo not restored after the interrupt")
	}
	if got := read(t, filepath.Join(g.home, "calls")); got != ghTokenCall {
		t.Errorf("gh calls = %q; want no login after an interrupt", got)
	}
	if !strings.HasSuffix(watcher.String(), "\nguest login interrupted\n") {
		t.Errorf("stderr = %q; want the interruption reported", watcher.String())
	}
	if _, err := master.WriteString("\n"); err != nil {
		t.Error(err)
	}
}

func TestAuthGHDisappearsAfterCheck(t *testing.T) {
	g, _, stderr := sampleGuest(t)
	g = hostTools(t, g, "rm")
	stub(t, g, "gh", `test "$2" = token
rm "$0"
exit 1`)
	setStdin(t, g, "placeholder\n")
	if err := g.auth(t.Context()); !errors.Is(err, exec.ErrNotFound) || stderr.Len() != 0 {
		t.Errorf("auth = %v, stderr = %q", err, stderr)
	}
}

func TestGuestTokenInputErrors(t *testing.T) {
	g, _, stderr := sampleGuest(t)
	g = g.withEnv("GH_TOKEN=placeholder")
	in, err := os.Open(g.home)
	if err != nil {
		t.Fatal(err)
	}
	g.in = in
	token, err := g.guestToken()
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
	if token != "" || !errors.Is(err, syscall.EISDIR) || !strings.Contains(err.Error(), "read token from guest stdin") {
		t.Errorf("read directory = %q, %v", token, err)
	}
	if token, err := g.guestToken(); token != "" || !errors.Is(err, syscall.EBADF) || !strings.Contains(err.Error(), "check guest terminal") {
		t.Errorf("closed input = %q, %v", token, err)
	}
	if token, err := g.promptToken(syscall.Termios{}); token != "" || !errors.Is(err, syscall.EBADF) || !strings.Contains(err.Error(), "disable terminal echo") || stderr.Len() != 0 {
		t.Errorf("prompt without echo control = %q, %v, stderr = %q", token, err, stderr)
	}
}

// disconnectOnPrompt closes the input synchronously, after hiding echo but before reading.
type disconnectOnPrompt struct {
	in       *os.File
	closeErr error
}

func (w *disconnectOnPrompt) Write(p []byte) (int, error) {
	if w.in != nil {
		w.closeErr = w.in.Close()
		w.in = nil
	}
	return len(p), nil
}

func TestGuestTokenTerminalDisconnect(t *testing.T) {
	_, slave := openPTY(t)
	g, _, _ := sampleGuest(t)
	in, err := os.OpenFile(slave.Name(), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	w := &disconnectOnPrompt{in: in}
	g.in, g.errOut = in, w
	token, err := g.guestToken()
	if w.in != nil {
		if closeErr := in.Close(); closeErr != nil {
			t.Error(closeErr)
		}
		t.Fatalf("prompt missing: %v", err)
	}
	if w.closeErr != nil {
		t.Fatal(w.closeErr)
	}
	if token != "" || !errors.Is(err, os.ErrClosed) || !errors.Is(err, syscall.EBADF) {
		t.Errorf("disconnect = %q, %v, want both read and restore errors", token, err)
	}
}

func TestRetryInterrupted(t *testing.T) {
	calls := 0
	err := retryInterrupted(func() syscall.Errno {
		calls++
		if calls == 1 {
			return syscall.EINTR
		}
		return syscall.EIO
	})
	if !errors.Is(err, syscall.EIO) || calls != 2 {
		t.Errorf("retry = %v after %d calls", err, calls)
	}
}
