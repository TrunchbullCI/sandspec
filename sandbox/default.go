package sandbox

// Default returns the backend for this machine: the simbox helper directly on
// Linux, and inside a Lima virtual machine on a Mac.
func Default() Backend { return Helper{} }
