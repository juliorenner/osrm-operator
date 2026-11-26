package storage

import (
	"fmt"
)

const buildStorageNamePattern = "%s-build"

func GetBuildStorageName(datasetName string) string {
	return fmt.Sprintf(buildStorageNamePattern, datasetName)
}
