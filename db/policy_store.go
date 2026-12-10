package db

// PutMeshPolicy persists the latest CA-signed authorization policy so a
// restarted node keeps enforcing the same allowlist without a bootstrap gap.
func PutMeshPolicy(data []byte) error {
	return PutRawKeyValue(string(BucketMeshPolicy), "current", data)
}

// GetMeshPolicy loads the persisted CA-signed policy JSON.
func GetMeshPolicy() ([]byte, error) {
	return GetRawKeyValue(string(BucketMeshPolicy), "current")
}
