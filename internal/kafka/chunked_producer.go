package kafka

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/IBM/sarama"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"

	"k8s-cluster-info-collector/internal/config"
	"k8s-cluster-info-collector/internal/models"
)

// ChunkedProducer handles sending cluster data in chunks to Kafka
type ChunkedProducer struct {
	producer     sarama.SyncProducer
	topic        string
	partition    int32
	logger       *logrus.Logger
	maxChunkSize int // Maximum size per chunk in bytes (default: 1MB)
}

// MessageType defines the type of message being sent
type MessageType string

const (
	MessageTypeSnapshotStart MessageType = "snapshot_start"
	MessageTypeResourceChunk MessageType = "resource_chunk"
	MessageTypeSnapshotEnd   MessageType = "snapshot_end"
	MessageTypeHeartbeat     MessageType = "heartbeat"
)

// ChunkMetadata contains metadata about the chunk
type ChunkMetadata struct {
	SnapshotID    string      `json:"snapshot_id"`
	MessageType   MessageType `json:"message_type"`
	ChunkIndex    int         `json:"chunk_index"`
	TotalChunks   int         `json:"total_chunks"`
	ResourceType  string      `json:"resource_type,omitempty"`
	ResourceCount int         `json:"resource_count,omitempty"`
	Timestamp     time.Time   `json:"timestamp"`
	ClusterName   string      `json:"cluster_name"`
}

// ChunkedMessage represents a single chunk of cluster data
type ChunkedMessage struct {
	Metadata ChunkMetadata `json:"metadata"`
	Data     interface{}   `json:"data"`
}

// SnapshotStartData contains snapshot initialization data
type SnapshotStartData struct {
	ClusterName     string            `json:"cluster_name"`
	Timestamp       time.Time         `json:"timestamp"`
	ResourceSummary map[string]int    `json:"resource_summary"` // resource_type -> count
	Metadata        map[string]string `json:"metadata,omitempty"`
}

// ResourceChunkData contains a chunk of resources
type ResourceChunkData struct {
	ResourceType string      `json:"resource_type"`
	Resources    interface{} `json:"resources"` // Will be []models.Deployment, []models.Pod, etc.
}

// SnapshotEndData contains snapshot completion data
type SnapshotEndData struct {
	Success      bool           `json:"success"`
	ErrorMessage string         `json:"error_message,omitempty"`
	ChunksSent   int            `json:"chunks_sent"`
	TotalSize    int64          `json:"total_size_bytes"`
	Duration     time.Duration  `json:"duration"`
	Summary      map[string]int `json:"summary"` // Final counts
}

// NewChunkedProducer creates a new chunked Kafka producer
func NewChunkedProducer(cfg *config.KafkaConfig, logger *logrus.Logger) (*ChunkedProducer, error) {
	if !cfg.Enabled {
		return nil, fmt.Errorf("kafka is not enabled")
	}

	// Configure Sarama with optimizations for chunked data
	config := sarama.NewConfig()
	config.Producer.RequiredAcks = sarama.WaitForAll
	config.Producer.Retry.Max = 3 // Reduced retries for faster failure detection
	config.Producer.Return.Successes = true
	config.Producer.Compression = sarama.CompressionLZ4      // Better for real-time streaming
	config.Producer.Flush.Frequency = 100 * time.Millisecond // Batch smaller chunks
	config.Producer.Flush.Messages = 10                      // Send in small batches
	config.Producer.MaxMessageBytes = 2 * 1024 * 1024        // 2MB max message size

	// Timeout configurations for large clusters
	config.Net.DialTimeout = 30 * time.Second
	config.Net.ReadTimeout = 30 * time.Second
	config.Net.WriteTimeout = 30 * time.Second

	producer, err := sarama.NewSyncProducer(cfg.Brokers, config)
	if err != nil {
		return nil, fmt.Errorf("failed to create chunked Kafka producer: %w", err)
	}

	maxChunkSize := 1024 * 1024 // 1MB default
	// Note: Add MaxMessageSize to KafkaConfig if needed for configuration

	logger.WithFields(logrus.Fields{
		"brokers":        cfg.Brokers,
		"topic":          cfg.Topic,
		"partition":      cfg.Partition,
		"max_chunk_size": maxChunkSize,
	}).Info("Chunked Kafka producer initialized")

	return &ChunkedProducer{
		producer:     producer,
		topic:        cfg.Topic,
		partition:    cfg.Partition,
		logger:       logger,
		maxChunkSize: maxChunkSize,
	}, nil
}

// SendClusterInfoChunked sends cluster information in optimized chunks
func (p *ChunkedProducer) SendClusterInfoChunked(clusterInfo *models.ClusterInfo) error {
	startTime := time.Now()
	snapshotID := uuid.New().String()

	p.logger.WithFields(logrus.Fields{
		"snapshot_id": snapshotID,
		"timestamp":   clusterInfo.Timestamp,
	}).Info("Starting chunked cluster info transmission")

	// 1. Send snapshot start message
	if err := p.sendSnapshotStart(snapshotID, clusterInfo); err != nil {
		return fmt.Errorf("failed to send snapshot start: %w", err)
	}

	totalChunks := 0
	totalSize := int64(0)

	// 2. Send resource chunks
	chunkHandlers := []func(string, *models.ClusterInfo) (int, int64, error){
		p.sendDeploymentChunks,
		p.sendPodChunks,
		p.sendNodeChunks,
		p.sendServiceChunks,
		p.sendIngressChunks,
		p.sendConfigMapChunks,
		p.sendSecretChunks,
		p.sendPVChunks,
		p.sendPVCChunks,
	}

	for _, handler := range chunkHandlers {
		chunks, size, err := handler(snapshotID, clusterInfo)
		if err != nil {
			p.sendSnapshotEnd(snapshotID, clusterInfo, false, err.Error(), totalChunks, totalSize, time.Since(startTime))
			return fmt.Errorf("failed to send resource chunks: %w", err)
		}
		totalChunks += chunks
		totalSize += size
	}

	// 3. Send snapshot end message
	if err := p.sendSnapshotEnd(snapshotID, clusterInfo, true, "", totalChunks, totalSize, time.Since(startTime)); err != nil {
		return fmt.Errorf("failed to send snapshot end: %w", err)
	}

	p.logger.WithFields(logrus.Fields{
		"snapshot_id":  snapshotID,
		"total_chunks": totalChunks,
		"total_size":   totalSize,
		"duration":     time.Since(startTime),
	}).Info("Chunked cluster info transmission completed")

	return nil
}

// sendSnapshotStart sends the snapshot initialization message
func (p *ChunkedProducer) sendSnapshotStart(snapshotID string, clusterInfo *models.ClusterInfo) error {
	summary := map[string]int{
		"deployments":              len(clusterInfo.Deployments),
		"pods":                     len(clusterInfo.Pods),
		"nodes":                    len(clusterInfo.Nodes),
		"services":                 len(clusterInfo.Services),
		"ingresses":                len(clusterInfo.Ingresses),
		"configmaps":               len(clusterInfo.ConfigMaps),
		"secrets":                  len(clusterInfo.Secrets),
		"persistent_volumes":       len(clusterInfo.PersistentVolumes),
		"persistent_volume_claims": len(clusterInfo.PersistentVolumeClaims),
	}

	startData := SnapshotStartData{
		ClusterName:     "default", // Could be extracted from context or config
		Timestamp:       clusterInfo.Timestamp,
		ResourceSummary: summary,
	}

	return p.sendChunk(snapshotID, MessageTypeSnapshotStart, "", 0, 0, 0, startData)
}

// sendSnapshotEnd sends the snapshot completion message
func (p *ChunkedProducer) sendSnapshotEnd(snapshotID string, clusterInfo *models.ClusterInfo, success bool, errMsg string, chunks int, size int64, duration time.Duration) error {
	endData := SnapshotEndData{
		Success:      success,
		ErrorMessage: errMsg,
		ChunksSent:   chunks,
		TotalSize:    size,
		Duration:     duration,
		Summary: map[string]int{
			"deployments":              len(clusterInfo.Deployments),
			"pods":                     len(clusterInfo.Pods),
			"nodes":                    len(clusterInfo.Nodes),
			"services":                 len(clusterInfo.Services),
			"ingresses":                len(clusterInfo.Ingresses),
			"configmaps":               len(clusterInfo.ConfigMaps),
			"secrets":                  len(clusterInfo.Secrets),
			"persistent_volumes":       len(clusterInfo.PersistentVolumes),
			"persistent_volume_claims": len(clusterInfo.PersistentVolumeClaims),
		},
	}

	return p.sendChunk(snapshotID, MessageTypeSnapshotEnd, "", 0, 0, 0, endData)
}

// sendChunk sends a single chunk to Kafka// Helper function to get resource count (simplified)
func getResourceCount(resources interface{}) []interface{} {
	// This would be implemented with proper type assertions
	// For now, return empty slice
	return []interface{}{}
}

// Individual resource chunk senders (implement chunking logic for each type)
func (p *ChunkedProducer) sendDeploymentChunks(snapshotID string, clusterInfo *models.ClusterInfo) (int, int64, error) {
	return p.sendResourceChunksWithLimit(snapshotID, "deployments", clusterInfo.Deployments)
}

func (p *ChunkedProducer) sendPodChunks(snapshotID string, clusterInfo *models.ClusterInfo) (int, int64, error) {
	return p.sendResourceChunksWithLimit(snapshotID, "pods", clusterInfo.Pods)
}

func (p *ChunkedProducer) sendNodeChunks(snapshotID string, clusterInfo *models.ClusterInfo) (int, int64, error) {
	return p.sendResourceChunksWithLimit(snapshotID, "nodes", clusterInfo.Nodes)
}

func (p *ChunkedProducer) sendServiceChunks(snapshotID string, clusterInfo *models.ClusterInfo) (int, int64, error) {
	return p.sendResourceChunksWithLimit(snapshotID, "services", clusterInfo.Services)
}

func (p *ChunkedProducer) sendIngressChunks(snapshotID string, clusterInfo *models.ClusterInfo) (int, int64, error) {
	return p.sendResourceChunksWithLimit(snapshotID, "ingresses", clusterInfo.Ingresses)
}

func (p *ChunkedProducer) sendConfigMapChunks(snapshotID string, clusterInfo *models.ClusterInfo) (int, int64, error) {
	return p.sendResourceChunksWithLimit(snapshotID, "configmaps", clusterInfo.ConfigMaps)
}

func (p *ChunkedProducer) sendSecretChunks(snapshotID string, clusterInfo *models.ClusterInfo) (int, int64, error) {
	return p.sendResourceChunksWithLimit(snapshotID, "secrets", clusterInfo.Secrets)
}

func (p *ChunkedProducer) sendPVChunks(snapshotID string, clusterInfo *models.ClusterInfo) (int, int64, error) {
	return p.sendResourceChunksWithLimit(snapshotID, "persistent_volumes", clusterInfo.PersistentVolumes)
}

func (p *ChunkedProducer) sendPVCChunks(snapshotID string, clusterInfo *models.ClusterInfo) (int, int64, error) {
	return p.sendResourceChunksWithLimit(snapshotID, "persistent_volume_claims", clusterInfo.PersistentVolumeClaims)
}

// sendResourceChunksWithLimit handles chunking for any resource type with size limits
func (p *ChunkedProducer) sendResourceChunksWithLimit(snapshotID, resourceType string, resources interface{}) (int, int64, error) {
	if resources == nil {
		return 0, 0, nil
	}

	// Create chunker with configurable limits
	chunker := NewResourceChunker(p.maxChunkSize, 100) // 100 items per chunk max

	var chunks []ChunkResult
	var err error

	// Use type-specific chunking based on resource type
	switch resourceType {
	case "deployments":
		if deployments, ok := resources.([]models.DeploymentInfo); ok {
			chunks, err = chunker.ChunkDeployments(deployments)
		}
	case "pods":
		if pods, ok := resources.([]models.PodInfo); ok {
			chunks, err = chunker.ChunkPods(pods)
		}
	case "nodes":
		if nodes, ok := resources.([]models.NodeInfo); ok {
			chunks, err = chunker.ChunkNodes(nodes)
		}
	case "services":
		if services, ok := resources.([]models.ServiceInfo); ok {
			chunks, err = chunker.ChunkServices(services)
		}
	case "ingresses":
		if ingresses, ok := resources.([]models.IngressInfo); ok {
			chunks, err = chunker.ChunkIngresses(ingresses)
		}
	case "configmaps":
		if configMaps, ok := resources.([]models.ConfigMapInfo); ok {
			chunks, err = chunker.ChunkConfigMaps(configMaps)
		}
	case "secrets":
		if secrets, ok := resources.([]models.SecretInfo); ok {
			chunks, err = chunker.ChunkSecrets(secrets)
		}
	case "persistent_volumes":
		if pvs, ok := resources.([]models.PersistentVolumeInfo); ok {
			chunks, err = chunker.ChunkPersistentVolumes(pvs)
		}
	case "persistent_volume_claims":
		if pvcs, ok := resources.([]models.PersistentVolumeClaimInfo); ok {
			chunks, err = chunker.ChunkPersistentVolumeClaims(pvcs)
		}
	default:
		return 0, 0, fmt.Errorf("unsupported resource type: %s", resourceType)
	}

	if err != nil {
		return 0, 0, fmt.Errorf("failed to chunk %s: %w", resourceType, err)
	}

	if len(chunks) == 0 {
		return 0, 0, nil
	}

	// Send each chunk
	totalSize := int64(0)
	for i, chunk := range chunks {
		data := ResourceChunkData{
			ResourceType: resourceType,
			Resources:    chunk.Data,
		}

		err := p.sendChunk(snapshotID, MessageTypeResourceChunk, resourceType, i, len(chunks), chunk.ItemCount, data)
		if err != nil {
			return 0, 0, fmt.Errorf("failed to send chunk %d/%d for %s: %w", i+1, len(chunks), resourceType, err)
		}

		totalSize += int64(chunk.SizeBytes)

		p.logger.WithFields(logrus.Fields{
			"snapshot_id":   snapshotID,
			"resource_type": resourceType,
			"chunk":         fmt.Sprintf("%d/%d", i+1, len(chunks)),
			"items":         chunk.ItemCount,
			"size_bytes":    chunk.SizeBytes,
		}).Debug("Resource chunk sent successfully")
	}

	p.logger.WithFields(logrus.Fields{
		"snapshot_id":   snapshotID,
		"resource_type": resourceType,
		"total_chunks":  len(chunks),
		"total_size":    totalSize,
	}).Info("All chunks sent for resource type")

	return len(chunks), totalSize, nil
}

// sendChunk sends a single chunk to Kafka
func (p *ChunkedProducer) sendChunk(snapshotID string, msgType MessageType, resourceType string, chunkIndex, totalChunks, resourceCount int, data interface{}) error {
	metadata := ChunkMetadata{
		SnapshotID:    snapshotID,
		MessageType:   msgType,
		ChunkIndex:    chunkIndex,
		TotalChunks:   totalChunks,
		ResourceType:  resourceType,
		ResourceCount: resourceCount,
		Timestamp:     time.Now(),
	}

	message := ChunkedMessage{
		Metadata: metadata,
		Data:     data,
	}

	jsonData, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("failed to marshal chunk: %w", err)
	}

	kafkaMessage := &sarama.ProducerMessage{
		Topic:     p.topic,
		Partition: p.partition,
		Value:     sarama.ByteEncoder(jsonData),
		Timestamp: time.Now(),
		Headers: []sarama.RecordHeader{
			{Key: []byte("snapshot_id"), Value: []byte(snapshotID)},
			{Key: []byte("message_type"), Value: []byte(msgType)},
			{Key: []byte("resource_type"), Value: []byte(resourceType)},
		},
	}

	partition, offset, err := p.producer.SendMessage(kafkaMessage)
	if err != nil {
		p.logger.WithError(err).WithFields(logrus.Fields{
			"snapshot_id":   snapshotID,
			"message_type":  msgType,
			"resource_type": resourceType,
			"chunk_index":   chunkIndex,
		}).Error("Failed to send chunk to Kafka")
		return fmt.Errorf("failed to send chunk to Kafka: %w", err)
	}

	p.logger.WithFields(logrus.Fields{
		"snapshot_id":   snapshotID,
		"message_type":  msgType,
		"resource_type": resourceType,
		"chunk_index":   chunkIndex,
		"partition":     partition,
		"offset":        offset,
		"size":          len(jsonData),
	}).Debug("Chunk sent to Kafka")

	return nil
}

// SendHeartbeat sends a heartbeat message to indicate the producer is alive
func (p *ChunkedProducer) SendHeartbeat() error {
	return p.sendChunk("heartbeat", MessageTypeHeartbeat, "", 0, 0, 0, map[string]interface{}{
		"timestamp": time.Now(),
		"producer":  "cluster-info-collector",
	})
}

// Close closes the chunked Kafka producer
func (p *ChunkedProducer) Close() error {
	if p.producer != nil {
		p.logger.Info("Closing chunked Kafka producer")
		return p.producer.Close()
	}
	return nil
}
