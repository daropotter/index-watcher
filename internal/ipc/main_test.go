package ipc

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/daropotter/index-watcher/internal/engine"
)

// childSocketEnv makes the test binary act as a client (used to connect as
// another user in the Linux peer-credential test).
const childSocketEnv = "IPC_TEST_CHILD_SOCKET"

func TestMain(m *testing.M) {
	if sock := os.Getenv(childSocketEnv); sock != "" {
		sum, err := Do(context.Background(), sock, &engine.Request{Op: "whoami"}, nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Print(sum.Message)
		os.Exit(0)
	}
	os.Exit(m.Run())
}
