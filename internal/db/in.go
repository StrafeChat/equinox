package db

// MaxINValues is how many values one `IN ?` may hold. ScyllaDB refuses a query whose
// partition-key IN list (max_partition_key_restrictions_per_query) or clustering-key IN list
// (max_clustering_key_restrictions_per_query) names more than 100 values, by default. A batched
// read over a list that can grow with an account (its rooms, the people in them, its spaces)
// goes through Chunks, or it fails outright once the account crosses the limit.
const MaxINValues = 100

// Chunks splits values into consecutive slices of at most MaxINValues, sharing values' array.
func Chunks[T any](values []T) [][]T {
	if len(values) == 0 {
		return nil
	}
	out := make([][]T, 0, (len(values)+MaxINValues-1)/MaxINValues)
	for len(values) > MaxINValues {
		out = append(out, values[:MaxINValues:MaxINValues])
		values = values[MaxINValues:]
	}
	return append(out, values)
}
