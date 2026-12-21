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

	// Default to cross-DC QUORUM unless the operator explicitly configures a local
	// consistency (e.g. LOCAL_QUORUM for low-latency multi-DC reads/writes). LWTs
	// always remain global SERIAL regardless of this setting.
	switch conf.Consistency {
	case "LOCAL_QUORUM":
		cluster.Consistency = gocql.LocalQuorum
	case "LOCAL_ONE":
		cluster.Consistency = gocql.LocalOne
	default:
		cluster.Consistency = gocql.Quorum
	}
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
