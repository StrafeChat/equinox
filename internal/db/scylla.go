package db

import (
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"

	"github.com/StrafeChat/equinox/internal/config"
)

func NewScylla(conf config.ScyllaConfig) (gocqlx.Session, error) {
	cluster := gocql.NewCluster(conf.Hosts...)
	cluster.Keyspace = conf.Keyspace
	cluster.Port = conf.Port

	cluster.Consistency = gocql.Quorum
	cluster.Timeout = 5 * time.Second
	cluster.ConnectTimeout = 5 * time.Second
	cluster.NumConns = 4
	cluster.RetryPolicy = &gocql.ExponentialBackoffRetryPolicy{
		NumRetries: 2,
		Min:        50 * time.Millisecond,
		Max:        500 * time.Millisecond,
	}

	// Token-aware routing reduces latency; round-robin for load distribution
	cluster.PoolConfig.HostSelectionPolicy =
		gocql.TokenAwareHostPolicy(
			gocql.RoundRobinHostPolicy(),
		)

	return gocqlx.WrapSession(cluster.CreateSession())
}
