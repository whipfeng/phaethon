package db

import bolt "go.etcd.io/bbolt"

// PutNodeCertCache stores a verified peer certificate DER. Private keys never
// enter this bucket; entries are revalidated against CA/roster after restart.
func PutNodeCertCache(nodeID string, der []byte) error {
	if nodeID == "" || len(der) == 0 {
		return nil
	}
	return PutRawKeyValue(string(BucketNodeCertCache), nodeID, der)
}

// DeleteNodeCertCache removes a revoked or superseded peer certificate.
func DeleteNodeCertCache(nodeID string) error {
	return DeleteKeyValue(string(BucketNodeCertCache), nodeID)
}

// ListNodeCertCache loads all cached public certificates.
func ListNodeCertCache() (map[string][]byte, error) {
	out := make(map[string][]byte)
	err := View(func(tx *bolt.Tx) error {
		b := tx.Bucket(BucketNodeCertCache)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			out[string(k)] = append([]byte(nil), v...)
			return nil
		})
	})
	return out, err
}

// PutMeshRoster persists the latest CA-signed roster so required mode can fail
// closed across restart without waiting for an unauthenticated bootstrap.
func PutMeshRoster(data []byte) error {
	return PutRawKeyValue(string(BucketMeshRoster), "current", data)
}

// GetMeshRoster loads the persisted CA-signed roster JSON.
func GetMeshRoster() ([]byte, error) {
	return GetRawKeyValue(string(BucketMeshRoster), "current")
}
