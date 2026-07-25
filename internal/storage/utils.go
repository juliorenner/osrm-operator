package storage

import (
	"fmt"
)

const (
	// 1. %s - OSRMDataset name
	writeStoragePattern = "%s-build"

	// 1. %s - OSRMDataset name
	// readOnlyStoragePattern = "%s-serve"
)

func GetBuildStorageName(datasetName string) string {
	return fmt.Sprintf(writeStoragePattern, datasetName)
}
