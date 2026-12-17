package db

import (
	"time"

	"github.com/gocql/gocql"
	"github.com/scylladb/gocqlx/v3"

	"github.com/StrafeChat/equinox/internal/config"
)

func NewScylla(conf config.ScyllaConfig) (gocqlx.Session, error) {
	return gocqlx.WrapSession(scyllaCluster(conf).CreateSession())
}

// scyllaCluster keeps routing and consistency together. A regional process only
// coordinates through its own DC; when it is unavailable, ingress must send new
// work to a healthy region rather than quietly hiding a broken local deployment.
func scyllaCluster(conf config.ScyllaConfig) *gocql.ClusterConfig {
	cluster := gocql.NewCluster(conf.Hosts...)
	cluster.Keyspace = conf.Keyspace
	cluster.Port = conf.Port

	// Local coordinator selection does not mean local consistency. Security state
	// and uniqueness claims must retain their existing cross-DC quorum semantics.
	cluster.Consistency = gocql.Quorum
	cluster.SerialConsistency = gocql.Serial
	cluster.Timeout = 5 * time.Second
	cluster.ConnectTimeout = 5 * time.Second
	cluster.NumConns = 4
	cluster.RetryPolicy = &gocql.ExponentialBackoffRetryPolicy{
		NumRetries: 2,
		Min:        50 * time.Millisecond,
		Max:        500 * time.Millisecond,
	}

	var policy gocql.HostSelectionPolicy = gocql.RoundRobinHostPolicy()
	if conf.LocalDC != "" {
		policy = gocql.DCAwareRoundRobinPolicy(conf.LocalDC)
		cluster.HostFilter = gocql.DataCentreHostFilter(conf.LocalDC)
	}
	cluster.PoolConfig.HostSelectionPolicy = gocql.TokenAwareHostPolicy(policy)
	return cluster
}
