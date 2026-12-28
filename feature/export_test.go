package feature

// Without runs f as a program whose flags are only those f defines.
func Without(f func()) {
	registry.Lock()
	all := registry.flags
	registry.flags = nil
	registry.Unlock()
	defer func() {
		registry.Lock()
		defer registry.Unlock()
		registry.flags = all
	}()
	f()
}
