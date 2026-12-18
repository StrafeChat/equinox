//go:build regionalfault

package messages

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// Disposable tests mount a control directory. Production binaries have no hook.
// Arm with "operation roomID"; READY contains IDs only. The test SIGKILLs this API.
func regionalMutationBarrier(operation string, roomID, messageID int64) {
	dir := os.Getenv("REGIONAL_FAULT_DIR")
	if dir == "" {
		return
	}
	raw, err := os.ReadFile(dir + "/arm")
	if err != nil || strings.TrimSpace(string(raw)) != operation+" "+strconv.FormatInt(roomID, 10) {
		return
	}
	if os.Rename(dir+"/arm", dir+"/claimed") != nil {
		return
	}
	if os.WriteFile(dir+"/ready", []byte(strconv.FormatInt(messageID, 10)), 0600) != nil {
		panic("regional barrier write failed")
	}
	for {
		time.Sleep(time.Second)
	}
}
