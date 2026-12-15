package id

import (
	"fmt"
	"log"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/bwmarrin/snowflake"
)

type Generator struct {
	mu   sync.Mutex
	node *snowflake.Node
}

func NewGenerator(nodeID int64) *Generator {
	n, err := snowflake.NewNode(nodeID)
	if err != nil {
		log.Fatalf("failed to create snowflake node: %v", err)
	}
	return &Generator{node: n}
}

func (g *Generator) Next() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return int64(g.node.Generate())
}

var defaultGenerator = NewGenerator(0)

type source struct{ next func() (int64, error) }

var externalSource atomic.Pointer[source]

// SetSource installs an authoritative allocator. A failed allocation must never fall
// back to a local sequence: another process may already own that node or sequence.
func SetSource(next func() (int64, error)) { externalSource.Store(&source{next: next}) }

// Init sets the default generator with the given node ID (0-1023). Call before using Next().
// Use SNOWFLAKE_NODE_ID env or unique per-instance IDs for federation/scaling.
func Init(nodeID int64) {
	if nodeID < 0 || nodeID > 1023 {
		log.Fatalf("snowflake node ID must be 0-1023, got %d", nodeID)
	}
	defaultGenerator = NewGenerator(nodeID)
	externalSource.Store(nil)
}

func Next() int64 {
	if src := externalSource.Load(); src != nil {
		value, err := src.next()
		if err != nil {
			panic(fmt.Errorf("ID allocation unavailable: %w", err))
		}
		return value
	}
	return defaultGenerator.Next()
}

// Format returns the string form of a snowflake ID (avoids JS number precision loss).
func Format(i int64) string {
	return strconv.FormatInt(i, 10)
}

// Parse parses a string snowflake ID to int64.
func Parse(s string) (int64, error) {
	return strconv.ParseInt(s, 10, 64)
}
