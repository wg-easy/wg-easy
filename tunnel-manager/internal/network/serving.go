package network

// A serving update carries the saved configuration and the keys whose
// removal needs confirmation. It has no replacement or publication fields.
type savedSettings struct {
	desiredConfig
	Kind string `json:"kind"`
}

type servingUpdate struct {
	savedSettings
	RevokedKeys []string `json:"revokedKeys"`
}

// Only the restart notice is a successful live save. A joined failure also
// reports independent live work to retry on the same generation.
func UpdateResult(err error) (any, error) {
	if OnlyPendingRestart(err) {
		return struct {
			RestartReason string `json:"restartReason"`
		}{err.Error()}, nil
	}
	return true, err
}
