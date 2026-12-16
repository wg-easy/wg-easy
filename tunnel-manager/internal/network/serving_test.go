package network

// The Linux fixtures build a full startup snapshot for both initial creation
// and subsequent saves. Submit only the settings a serving update accepts.
func (m *Manager) ApplySettings(name string, s Startup) error {
	saved := savedSettings{desiredConfig: s.desired(), Kind: m.generation(name).base.kind}
	return m.applyServing(name, saved, s.RevokedKeys, update)
}

func (m *Manager) ReconcileAccess(name string, s Startup, rejected map[int]PeerExport) error {
	return m.applyAccess(name, grantSnapshot{desiredConfig: s.desired(), ExportFields: rejected}, s.RevokedKeys)
}
