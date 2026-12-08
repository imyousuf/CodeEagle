package embedded

// OnClose transfers an ownership lease to this handle. Call once before
// publishing the handle to other goroutines. Borrowed views never own leases.
// The callback runs after Badger closes and only once, including repeated Close.
func (s *BranchStore) OnClose(release func() error) {
	if s.borrowed {
		panic("borrowed graph view cannot own a lease")
	}
	if s.afterClose != nil {
		panic("graph handle already owns a lease")
	}
	s.afterClose = release
}
