package stargate

import (
	"errors"
	"testing"

	"github.com/gorilla/websocket"
)

func TestHowEnded(t *testing.T) {
	for _, c := range []struct {
		err    error
		hungUp bool
		want   string
	}{
		{&websocket.CloseError{Code: websocket.CloseNormalClosure}, false, EndClosed},
		{&websocket.CloseError{Code: 4000}, false, EndClosed},
		{&websocket.CloseError{Code: websocket.CloseAbnormalClosure}, false, EndLost},
		{errors.New("i/o timeout"), false, EndLost},
		{errors.New("use of closed network connection"), true, EndServer},
	} {
		client := &Client{}
		client.hungUp.Store(c.hungUp)
		if got := client.howEnded(c.err); got != c.want {
			t.Errorf("%v (hung up: %v): %q, want %q", c.err, c.hungUp, got, c.want)
		}
	}
}
