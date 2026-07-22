package command

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestUnknownArgumentsForwardToLaunch(t *testing.T) {
	var received []string
	app := App{
		Out: &bytes.Buffer{}, Err: &bytes.Buffer{},
		Handlers: Handlers{Launch: func(_ context.Context, args []string) error {
			received = append([]string(nil), args...)
			return nil
		}},
	}
	if code := app.Run(context.Background(), []string{"-C", "/repo", "fix it"}); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if want := []string{"-C", "/repo", "fix it"}; !reflect.DeepEqual(received, want) {
		t.Fatalf("got %q want %q", received, want)
	}
}

func TestPublicSubcommandRouting(t *testing.T) {
	var received []string
	app := App{
		Out: &bytes.Buffer{}, Err: &bytes.Buffer{},
		Handlers: Handlers{Resume: func(_ context.Context, args []string) error {
			received = append([]string(nil), args...)
			return nil
		}},
	}
	if code := app.Run(context.Background(), []string{"resume", "thread-id"}); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if want := []string{"thread-id"}; !reflect.DeepEqual(received, want) {
		t.Fatalf("got %q want %q", received, want)
	}
}

func TestHelpDoesNotLaunch(t *testing.T) {
	var out bytes.Buffer
	called := false
	app := App{
		Out: &out, Err: &bytes.Buffer{},
		Handlers: Handlers{Launch: func(context.Context, []string) error {
			called = true
			return nil
		}},
	}
	if code := app.Run(context.Background(), []string{"--help"}); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if called {
		t.Fatal("launch called for help")
	}
	if out.Len() == 0 {
		t.Fatal("missing help output")
	}
}

func TestHandlerErrorCannotInjectTerminalControls(t *testing.T) {
	var output bytes.Buffer
	app := App{
		Out: &output,
		Err: &output,
		Handlers: Handlers{Launch: func(context.Context, []string) error {
			return fmt.Errorf("bad\x1b[31m\npath")
		}},
	}
	if code := app.Run(context.Background(), nil); code != 1 {
		t.Fatalf("code = %d", code)
	}
	if strings.Contains(output.String(), "\x1b") || !strings.Contains(output.String(), "bad[31m path") {
		t.Fatalf("unsafe diagnostic = %q", output.String())
	}
}
