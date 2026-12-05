package grants

import "time"

// GrantStatus is the state a grant shows in the app.
type GrantStatus string

const (
	StatusActive            GrantStatus = "active"
	StatusExpired           GrantStatus = "expired"
	StatusRevoked           GrantStatus = "revoked"
	StatusRevokePending     GrantStatus = "revoke_pending"
	StatusOwnerNotDelegated GrantStatus = "owner_not_delegated"
)

// StatusOf names the state of vg from its on-chain state at one head. Only the chain
// says revoked: a disabled delegation, or an owner nonce that moved past the grant.
// A revoke the user sent stays pending until then, even once it is included.
func StatusOf(vg VerifiedGrant, st OnchainState, revokePending bool, now time.Time) GrantStatus {
	switch {
	case st.Disabled || !st.NonceMatches:
		return StatusRevoked
	case revokePending:
		return StatusRevokePending
	case !st.SmartAccount:
		return StatusOwnerNotDelegated
	case uint64(max(now.Unix(), 0)) >= vg.Grant.Expiry:
		return StatusExpired
	default:
		return StatusActive
	}
}
