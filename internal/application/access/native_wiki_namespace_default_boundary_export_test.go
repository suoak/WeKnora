package access

// Test-only observation of construction, not a resource/context/proof getter.
func (h *NativeWikiN1ForTest) BoundaryHasOwnerForTest() bool {
	return h != nil && h.op != nil && h.op.owner != nil
}
