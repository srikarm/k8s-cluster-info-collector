package kafka

import (
	"encoding/json"
	"fmt"
	"reflect"

	"k8s-cluster-info-collector/internal/models"
)

// ResourceChunker handles intelligent chunking of different resource types
type ResourceChunker struct {
	maxChunkSizeBytes int
	maxItemsPerChunk  int
}

// NewResourceChunker creates a new resource chunker
func NewResourceChunker(maxChunkSizeBytes, maxItemsPerChunk int) *ResourceChunker {
	return &ResourceChunker{
		maxChunkSizeBytes: maxChunkSizeBytes,
		maxItemsPerChunk:  maxItemsPerChunk,
	}
}

// ChunkResult contains information about a chunk
type ChunkResult struct {
	Data      interface{}
	SizeBytes int
	ItemCount int
}

// ChunkDeployments chunks deployment data intelligently
func (rc *ResourceChunker) ChunkDeployments(deployments []models.DeploymentInfo) ([]ChunkResult, error) {
	return rc.chunkGeneric(deployments, "deployments")
}

// ChunkPods chunks pod data intelligently (pods can be large due to metrics)
func (rc *ResourceChunker) ChunkPods(pods []models.PodInfo) ([]ChunkResult, error) {
	// Pods might need smaller chunks due to metric data
	return rc.chunkGeneric(pods, "pods")
}

// ChunkNodes chunks node data
func (rc *ResourceChunker) ChunkNodes(nodes []models.NodeInfo) ([]ChunkResult, error) {
	return rc.chunkGeneric(nodes, "nodes")
}

// ChunkServices chunks service data
func (rc *ResourceChunker) ChunkServices(services []models.ServiceInfo) ([]ChunkResult, error) {
	return rc.chunkGeneric(services, "services")
}

// ChunkIngresses chunks ingress data
func (rc *ResourceChunker) ChunkIngresses(ingresses []models.IngressInfo) ([]ChunkResult, error) {
	return rc.chunkGeneric(ingresses, "ingresses")
}

// ChunkConfigMaps chunks configmap data
func (rc *ResourceChunker) ChunkConfigMaps(configMaps []models.ConfigMapInfo) ([]ChunkResult, error) {
	return rc.chunkGeneric(configMaps, "configmaps")
}

// ChunkSecrets chunks secret data
func (rc *ResourceChunker) ChunkSecrets(secrets []models.SecretInfo) ([]ChunkResult, error) {
	return rc.chunkGeneric(secrets, "secrets")
}

// ChunkPersistentVolumes chunks PV data
func (rc *ResourceChunker) ChunkPersistentVolumes(pvs []models.PersistentVolumeInfo) ([]ChunkResult, error) {
	return rc.chunkGeneric(pvs, "persistent_volumes")
}

// ChunkPersistentVolumeClaims chunks PVC data
func (rc *ResourceChunker) ChunkPersistentVolumeClaims(pvcs []models.PersistentVolumeClaimInfo) ([]ChunkResult, error) {
	return rc.chunkGeneric(pvcs, "persistent_volume_claims")
}

// chunkGeneric provides intelligent chunking for any resource type
func (rc *ResourceChunker) chunkGeneric(resources interface{}, resourceType string) ([]ChunkResult, error) {
	rv := reflect.ValueOf(resources)
	if rv.Kind() != reflect.Slice {
		return nil, fmt.Errorf("resources must be a slice, got %T", resources)
	}

	totalItems := rv.Len()
	if totalItems == 0 {
		return []ChunkResult{}, nil
	}

	// Estimate size per item by marshaling a sample
	sampleSize := rc.estimateItemSize(rv.Index(0).Interface())

	// Calculate optimal chunk size
	itemsPerChunk := rc.calculateOptimalChunkSize(sampleSize, totalItems)

	var chunks []ChunkResult

	for i := 0; i < totalItems; i += itemsPerChunk {
		end := i + itemsPerChunk
		if end > totalItems {
			end = totalItems
		}

		// Extract slice chunk
		chunk := rv.Slice(i, end).Interface()

		// Calculate actual size
		jsonData, err := json.Marshal(chunk)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal chunk: %w", err)
		}

		chunks = append(chunks, ChunkResult{
			Data:      chunk,
			SizeBytes: len(jsonData),
			ItemCount: end - i,
		})
	}

	return chunks, nil
}

// estimateItemSize estimates the JSON size of a single item
func (rc *ResourceChunker) estimateItemSize(item interface{}) int {
	jsonData, err := json.Marshal(item)
	if err != nil {
		return 1024 // Default fallback size
	}
	return len(jsonData)
}

// calculateOptimalChunkSize determines the best number of items per chunk
func (rc *ResourceChunker) calculateOptimalChunkSize(itemSize, totalItems int) int {
	// Calculate based on size constraint
	itemsBasedOnSize := rc.maxChunkSizeBytes / itemSize
	if itemsBasedOnSize <= 0 {
		itemsBasedOnSize = 1 // At least one item
	}

	// Apply max items constraint
	if itemsBasedOnSize > rc.maxItemsPerChunk {
		itemsBasedOnSize = rc.maxItemsPerChunk
	}

	// Ensure we don't exceed total items
	if itemsBasedOnSize > totalItems {
		itemsBasedOnSize = totalItems
	}

	return itemsBasedOnSize
}

// GetOptimalChunkConfig returns recommended chunk configuration for different cluster sizes
func GetOptimalChunkConfig(estimatedClusterSize string) (maxChunkSizeBytes, maxItemsPerChunk int) {
	switch estimatedClusterSize {
	case "small": // < 100 pods
		return 512 * 1024, 50 // 512KB, 50 items
	case "medium": // 100-1000 pods
		return 1024 * 1024, 100 // 1MB, 100 items
	case "large": // 1000-5000 pods
		return 2 * 1024 * 1024, 200 // 2MB, 200 items
	case "xlarge": // > 5000 pods
		return 4 * 1024 * 1024, 500 // 4MB, 500 items
	default:
		return 1024 * 1024, 100 // Default: 1MB, 100 items
	}
}
