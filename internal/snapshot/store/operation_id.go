package store

import (
	"encoding/hex"

	"github.com/zigai/sesh/internal/snapshot/model"
)

const operationIDBytes = 16

func ValidOperationID(id string) bool {
	return len(id) == operationIDBytes*2 && model.ValidID(id) && validHex(id)
}

func validHex(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && hex.EncodeToString(decoded) == value
}
