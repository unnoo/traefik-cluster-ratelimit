package redis

import (
	"bufio"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Simulate a Redis restart between two requests on a pooled connection.
func TestReloadOnlyOnNoScript(t *testing.T) {
	for _, tc := range []struct {
		reply  string
		reload bool
	}{
		{"-NOSCRIPT No matching script. Please use EVAL.\r\n", true},
		{"-ERR script execution failed\r\n", false},
	} {
		t.Run(strings.Fields(tc.reply)[0], func(t *testing.T) {
			conn, server := net.Pipe()
			defer conn.Close()
			client := &ClientImpl{conns: make(chan net.Conn, 1), maxIdle: 1, connectionTimeout: time.Second}
			client.conns <- conn
			script := client.NewScript("return 1").(*ScriptImpl)
			script.setSha(strings.Repeat("a", 40))
			done := make(chan error, 1)
			go func() {
				defer server.Close()
				reader := bufio.NewReader(server)
				replies := []string{tc.reply}
				if tc.reload {
					replies = append(replies, "$40\r\n"+strings.Repeat("b", 40)+"\r\n", ":1\r\n")
				}
				for i, reply := range replies {
					// EVALSHA <sha> 0 and SCRIPT LOAD <body> each have three arguments.
					request := ""
					for j := 0; j < 7; j++ {
						line, err := reader.ReadString('\n')
						if err != nil {
							done <- err
							return
						}
						request += line
					}
					if !strings.Contains(request, []string{"EVALSHA", "LOAD", strings.Repeat("b", 40)}[i]) {
						done <- errors.New("unexpected request: " + request)
						return
					}
					if _, err := io.WriteString(server, reply); err != nil {
						done <- err
						return
					}
				}
				done <- nil
			}()
			result, err := script.Run(nil)
			if tc.reload {
				require.NoError(t, err)
				require.Equal(t, int64(1), result)
			} else {
				require.ErrorContains(t, err, "script execution failed")
			}
			require.NoError(t, <-done)
		})
	}
}

type failingScript struct{}

func (failingScript) Run([]string, ...interface{}) (interface{}, error) {
	return nil, errors.New("redis unavailable")
}

func TestBreakerConcurrentFailures(t *testing.T) {
	breaker := NewScriptWithBreaker(failingScript{}, 1, 60)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = breaker.Run(nil)
		}()
	}
	wg.Wait()
	_, err := breaker.Run(nil)
	require.EqualError(t, err, "breaker opened")
}
