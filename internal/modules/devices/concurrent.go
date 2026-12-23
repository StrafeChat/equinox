package devices

import (
	"errors"
	"sync"

	"github.com/StrafeChat/equinox/internal/safego"
)

// keyConcurrency is how many users or devices one key request works on at once. A key share
// in a large room names every member and hundreds of devices; done one after another, each
// paid the database's latency in turn and the sender waited for the sum.
const keyConcurrency = 16

// Concurrently calls fn for 0..n-1, at most keyConcurrency at a time, waits for all of them
// and returns the first error by index. fn must write only to its own index's results. A
// panic counts as an error, so a check that did not finish is never taken for a pass.
func Concurrently(n int, fn func(i int) error) error {
	errs := make([]error, n)
	sem := make(chan struct{}, keyConcurrency)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		safego.Go("devices", func() {
			defer wg.Done()
			defer func() { <-sem }()
			errs[i] = errors.New("key task did not finish")
			errs[i] = fn(i)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
