// Package exec schedules markers over the follow-edge dependency DAG:
// topological order, stable-sorted ready set, cycle detection, capped
// parallelism.
package exec
