package upstream

import "sync"

// MaxParallel bounds how many upstream calls one API request runs at once.
const MaxParallel = 5

// RunAll runs fns with at most limit in flight and returns the first error in
// argument order (so the reported error does not depend on scheduling).
func RunAll(limit int, fns ...func() error) error {
	if limit < 1 {
		limit = 1
	}
	errs := make([]error, len(fns))
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i, fn := range fns {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			errs[i] = fn()
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
