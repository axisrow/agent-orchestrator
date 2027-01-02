package domain

// AdmissionWorkerMember is one nonterminated local worker in the durable
// occupancy floor. Generation is the mode-qualified runtime launch or
// controller generation, empty when no exact generation is recorded.
// Membership is a database fact, not proof that the runtime is live.
type AdmissionWorkerMember struct {
	ID, Generation string
}

// AdmissionOccupancyMembership is the exact read-only member projection of
// AdmissionObservationBasis, read in the same store transaction. Every
// nonterminated worker and unlinked claim contributing to DurableFloor appears
// once. An explicit empty slice is a measured zero, not missing evidence.
type AdmissionOccupancyMembership struct {
	Basis          AdmissionObservationBasis
	Workers        []AdmissionWorkerMember
	UnlinkedClaims []string
}
