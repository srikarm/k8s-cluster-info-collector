package kafka

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/IBM/sarama"
	"github.com/sirupsen/logrus"

	"k8s-cluster-info-collector/internal/config"
	"k8s-cluster-info-collector/internal/models"
	"k8s-cluster-info-collector/internal/store"
)

// ChunkedConsumer handles consuming chunked cluster data from Kafka
type ChunkedConsumer struct {
	consumer sarama.ConsumerGroup
	topics   []string
	store    *store.Store
	logger   *logrus.Logger
	groupID  string

	// Snapshot reconstruction
	activeSnapshots sync.Map // snapshotID -> *SnapshotReconstructor

	// Metrics
	messagesProcessed int64
	chunksReceived    int64
	snapshotsComplete int64
	lastMessageTime   time.Time
}

// SnapshotReconstructor manages the reconstruction of a chunked snapshot
type SnapshotReconstructor struct {
	SnapshotID     string
	StartTime      time.Time
	LastActivity   time.Time
	Metadata       SnapshotStartData
	ExpectedChunks map[string]int         // resource_type -> expected_chunk_count
	ReceivedChunks map[string][]ChunkData // resource_type -> []chunks
	CompletedTypes map[string]bool
	mutex          sync.RWMutex
	Status         string // "active", "completed", "failed", "timeout"
}

// ChunkData represents received chunk data
type ChunkData struct {
	ChunkIndex int
	Data       ResourceChunkData
	Timestamp  time.Time
}

// NewChunkedConsumer creates a new chunked Kafka consumer
func NewChunkedConsumer(cfg *config.KafkaConfig, store *store.Store, logger *logrus.Logger) (*ChunkedConsumer, error) {
	if !cfg.Enabled {
		return nil, fmt.Errorf("kafka is not enabled")
	}

	// Configure Sarama for chunked consumption
	config := sarama.NewConfig()
	config.Consumer.Group.Rebalance.Strategy = sarama.BalanceStrategyRoundRobin
	config.Consumer.Offsets.Initial = sarama.OffsetNewest
	config.Consumer.Group.Session.Timeout = 10 * time.Second
	config.Consumer.Group.Heartbeat.Interval = 3 * time.Second
	config.Consumer.Return.Errors = true
	config.Consumer.Fetch.Max = 10 * 1024 * 1024 // 10MB for large chunks

	// Create consumer group
	consumerGroup, err := sarama.NewConsumerGroup(cfg.Brokers, "cluster-info-chunked-consumer", config)
	if err != nil {
		return nil, fmt.Errorf("failed to create consumer group: %w", err)
	}

	logger.WithFields(logrus.Fields{
		"brokers":  cfg.Brokers,
		"topic":    cfg.Topic,
		"group_id": "cluster-info-chunked-consumer",
	}).Info("Chunked Kafka consumer initialized")

	return &ChunkedConsumer{
		consumer:        consumerGroup,
		topics:          []string{cfg.Topic},
		store:           store,
		logger:          logger,
		groupID:         "cluster-info-chunked-consumer",
		activeSnapshots: sync.Map{},
	}, nil
}

// Start starts the chunked consumer
func (c *ChunkedConsumer) Start(ctx context.Context) error {
	// Start cleanup goroutine for stale snapshots
	go c.cleanupStaleSnapshots(ctx)

	// Start consuming
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
			err := c.consumer.Consume(ctx, c.topics, c)
			if err != nil {
				c.logger.WithError(err).Error("Error from consumer")
				return err
			}
		}
	}
}

// Stop stops the chunked consumer
func (c *ChunkedConsumer) Stop() error {
	c.logger.Info("Stopping chunked Kafka consumer")
	return c.consumer.Close()
}

// Setup is run at the beginning of a new session, before ConsumeClaim
func (c *ChunkedConsumer) Setup(sarama.ConsumerGroupSession) error {
	c.logger.Info("Chunked consumer session started")
	return nil
}

// Cleanup is run at the end of a session, once all ConsumeClaim goroutines have exited
func (c *ChunkedConsumer) Cleanup(sarama.ConsumerGroupSession) error {
	c.logger.Info("Chunked consumer session ended")
	return nil
}

// ConsumeClaim handles incoming messages
func (c *ChunkedConsumer) ConsumeClaim(session sarama.ConsumerGroupSession, claim sarama.ConsumerGroupClaim) error {
	for {
		select {
		case message := <-claim.Messages():
			if message == nil {
				return nil
			}

			c.lastMessageTime = time.Now()
			c.messagesProcessed++

			if err := c.processChunkedMessage(message); err != nil {
				c.logger.WithError(err).WithFields(logrus.Fields{
					"topic":     message.Topic,
					"partition": message.Partition,
					"offset":    message.Offset,
				}).Error("Failed to process chunked message")
				// Continue processing other messages
			}

			session.MarkMessage(message, "")

		case <-session.Context().Done():
			return nil
		}
	}
}

// processChunkedMessage processes a single chunked message
func (c *ChunkedConsumer) processChunkedMessage(msg *sarama.ConsumerMessage) error {
	var chunkedMsg ChunkedMessage
	if err := json.Unmarshal(msg.Value, &chunkedMsg); err != nil {
		return fmt.Errorf("failed to unmarshal chunked message: %w", err)
	}

	c.chunksReceived++

	c.logger.WithFields(logrus.Fields{
		"snapshot_id":   chunkedMsg.Metadata.SnapshotID,
		"message_type":  chunkedMsg.Metadata.MessageType,
		"resource_type": chunkedMsg.Metadata.ResourceType,
		"chunk_index":   chunkedMsg.Metadata.ChunkIndex,
		"total_chunks":  chunkedMsg.Metadata.TotalChunks,
	}).Debug("Processing chunked message")

	switch chunkedMsg.Metadata.MessageType {
	case MessageTypeSnapshotStart:
		return c.handleSnapshotStart(chunkedMsg)
	case MessageTypeResourceChunk:
		return c.handleResourceChunk(chunkedMsg)
	case MessageTypeSnapshotEnd:
		return c.handleSnapshotEnd(chunkedMsg)
	case MessageTypeHeartbeat:
		return c.handleHeartbeat(chunkedMsg)
	default:
		return fmt.Errorf("unknown message type: %s", chunkedMsg.Metadata.MessageType)
	}
}

// handleSnapshotStart handles snapshot start messages
func (c *ChunkedConsumer) handleSnapshotStart(msg ChunkedMessage) error {
	snapshotID := msg.Metadata.SnapshotID

	startData, ok := msg.Data.(map[string]interface{})
	if !ok {
		return fmt.Errorf("invalid snapshot start data format")
	}

	// Parse start data
	var snapshotStart SnapshotStartData
	jsonData, _ := json.Marshal(startData)
	if err := json.Unmarshal(jsonData, &snapshotStart); err != nil {
		return fmt.Errorf("failed to parse snapshot start data: %w", err)
	}

	reconstructor := &SnapshotReconstructor{
		SnapshotID:     snapshotID,
		StartTime:      time.Now(),
		LastActivity:   time.Now(),
		Metadata:       snapshotStart,
		ExpectedChunks: make(map[string]int),
		ReceivedChunks: make(map[string][]ChunkData),
		CompletedTypes: make(map[string]bool),
		Status:         "active",
	}

	c.activeSnapshots.Store(snapshotID, reconstructor)

	c.logger.WithFields(logrus.Fields{
		"snapshot_id":      snapshotID,
		"cluster_name":     snapshotStart.ClusterName,
		"resource_summary": snapshotStart.ResourceSummary,
	}).Info("Started snapshot reconstruction")

	return nil
}

// handleResourceChunk handles resource chunk messages
func (c *ChunkedConsumer) handleResourceChunk(msg ChunkedMessage) error {
	snapshotID := msg.Metadata.SnapshotID

	rawReconstructor, exists := c.activeSnapshots.Load(snapshotID)
	if !exists {
		return fmt.Errorf("received chunk for unknown snapshot: %s", snapshotID)
	}

	reconstructor := rawReconstructor.(*SnapshotReconstructor)
	reconstructor.mutex.Lock()
	defer reconstructor.mutex.Unlock()

	reconstructor.LastActivity = time.Now()

	// Parse resource chunk data
	resourceData, ok := msg.Data.(map[string]interface{})
	if !ok {
		return fmt.Errorf("invalid resource chunk data format")
	}

	var chunkData ResourceChunkData
	jsonData, _ := json.Marshal(resourceData)
	if err := json.Unmarshal(jsonData, &chunkData); err != nil {
		return fmt.Errorf("failed to parse resource chunk data: %w", err)
	}

	resourceType := msg.Metadata.ResourceType

	// Initialize resource type if not exists
	if _, exists := reconstructor.ReceivedChunks[resourceType]; !exists {
		reconstructor.ReceivedChunks[resourceType] = make([]ChunkData, msg.Metadata.TotalChunks)
		reconstructor.ExpectedChunks[resourceType] = msg.Metadata.TotalChunks
	}

	// Store chunk data
	reconstructor.ReceivedChunks[resourceType][msg.Metadata.ChunkIndex] = ChunkData{
		ChunkIndex: msg.Metadata.ChunkIndex,
		Data:       chunkData,
		Timestamp:  time.Now(),
	}

	// Check if this resource type is complete
	chunks := reconstructor.ReceivedChunks[resourceType]
	complete := true
	for i := 0; i < len(chunks); i++ {
		if chunks[i].ChunkIndex != i {
			complete = false
			break
		}
	}

	if complete && !reconstructor.CompletedTypes[resourceType] {
		reconstructor.CompletedTypes[resourceType] = true
		c.logger.WithFields(logrus.Fields{
			"snapshot_id":   snapshotID,
			"resource_type": resourceType,
			"chunks":        len(chunks),
		}).Info("Resource type chunks completed")
	}

	return nil
}

// handleSnapshotEnd handles snapshot end messages and triggers reconstruction
func (c *ChunkedConsumer) handleSnapshotEnd(msg ChunkedMessage) error {
	snapshotID := msg.Metadata.SnapshotID

	rawReconstructor, exists := c.activeSnapshots.Load(snapshotID)
	if !exists {
		return fmt.Errorf("received end for unknown snapshot: %s", snapshotID)
	}

	reconstructor := rawReconstructor.(*SnapshotReconstructor)

	// Parse end data
	endData, ok := msg.Data.(map[string]interface{})
	if !ok {
		return fmt.Errorf("invalid snapshot end data format")
	}

	var snapshotEnd SnapshotEndData
	jsonData, _ := json.Marshal(endData)
	if err := json.Unmarshal(jsonData, &snapshotEnd); err != nil {
		return fmt.Errorf("failed to parse snapshot end data: %w", err)
	}

	if !snapshotEnd.Success {
		reconstructor.Status = "failed"
		c.logger.WithFields(logrus.Fields{
			"snapshot_id": snapshotID,
			"error":       snapshotEnd.ErrorMessage,
		}).Error("Snapshot failed at producer")
		c.activeSnapshots.Delete(snapshotID)
		return nil
	}

	// Reconstruct and store the complete cluster info
	clusterInfo, err := c.reconstructClusterInfo(reconstructor)
	if err != nil {
		reconstructor.Status = "failed"
		c.logger.WithError(err).WithField("snapshot_id", snapshotID).Error("Failed to reconstruct cluster info")
		c.activeSnapshots.Delete(snapshotID)
		return err
	}

	// Store in database
	if err := c.store.StoreClusterInfo(*clusterInfo); err != nil {
		c.logger.WithError(err).WithField("snapshot_id", snapshotID).Error("Failed to store reconstructed cluster info")
		return err
	}

	reconstructor.Status = "completed"
	c.snapshotsComplete++

	c.logger.WithFields(logrus.Fields{
		"snapshot_id":         snapshotID,
		"reconstruction_time": time.Since(reconstructor.StartTime),
		"chunks_processed":    snapshotEnd.ChunksSent,
		"total_size":          snapshotEnd.TotalSize,
	}).Info("Snapshot reconstruction completed and stored")

	c.activeSnapshots.Delete(snapshotID)
	return nil
}

// handleHeartbeat handles heartbeat messages
func (c *ChunkedConsumer) handleHeartbeat(msg ChunkedMessage) error {
	c.logger.Debug("Received heartbeat from producer")
	return nil
}

// reconstructClusterInfo reconstructs a complete ClusterInfo from chunks
func (c *ChunkedConsumer) reconstructClusterInfo(reconstructor *SnapshotReconstructor) (*models.ClusterInfo, error) {
	reconstructor.mutex.RLock()
	defer reconstructor.mutex.RUnlock()

	clusterInfo := &models.ClusterInfo{
		Timestamp: reconstructor.Metadata.Timestamp,
	}

	// Reconstruct each resource type
	for resourceType, chunks := range reconstructor.ReceivedChunks {
		switch resourceType {
		case "deployments":
			deployments, err := c.reconstructDeployments(chunks)
			if err != nil {
				return nil, fmt.Errorf("failed to reconstruct deployments: %w", err)
			}
			clusterInfo.Deployments = deployments

		case "pods":
			pods, err := c.reconstructPods(chunks)
			if err != nil {
				return nil, fmt.Errorf("failed to reconstruct pods: %w", err)
			}
			clusterInfo.Pods = pods

		case "nodes":
			nodes, err := c.reconstructNodes(chunks)
			if err != nil {
				return nil, fmt.Errorf("failed to reconstruct nodes: %w", err)
			}
			clusterInfo.Nodes = nodes

		case "services":
			services, err := c.reconstructServices(chunks)
			if err != nil {
				return nil, fmt.Errorf("failed to reconstruct services: %w", err)
			}
			clusterInfo.Services = services

		case "ingresses":
			ingresses, err := c.reconstructIngresses(chunks)
			if err != nil {
				return nil, fmt.Errorf("failed to reconstruct ingresses: %w", err)
			}
			clusterInfo.Ingresses = ingresses

		case "configmaps":
			configMaps, err := c.reconstructConfigMaps(chunks)
			if err != nil {
				return nil, fmt.Errorf("failed to reconstruct configmaps: %w", err)
			}
			clusterInfo.ConfigMaps = configMaps

		case "secrets":
			secrets, err := c.reconstructSecrets(chunks)
			if err != nil {
				return nil, fmt.Errorf("failed to reconstruct secrets: %w", err)
			}
			clusterInfo.Secrets = secrets

		case "persistent_volumes":
			pvs, err := c.reconstructPersistentVolumes(chunks)
			if err != nil {
				return nil, fmt.Errorf("failed to reconstruct persistent volumes: %w", err)
			}
			clusterInfo.PersistentVolumes = pvs

		case "persistent_volume_claims":
			pvcs, err := c.reconstructPersistentVolumeClaims(chunks)
			if err != nil {
				return nil, fmt.Errorf("failed to reconstruct persistent volume claims: %w", err)
			}
			clusterInfo.PersistentVolumeClaims = pvcs
		}
	}

	return clusterInfo, nil
}

// Resource reconstruction helper methods
func (c *ChunkedConsumer) reconstructDeployments(chunks []ChunkData) ([]models.DeploymentInfo, error) {
	var deployments []models.DeploymentInfo
	for _, chunk := range chunks {
		if chunkDeployments, ok := chunk.Data.Resources.([]models.DeploymentInfo); ok {
			deployments = append(deployments, chunkDeployments...)
		} else {
			// Try to unmarshal from interface{}
			jsonData, _ := json.Marshal(chunk.Data.Resources)
			var chunkDeployments []models.DeploymentInfo
			if err := json.Unmarshal(jsonData, &chunkDeployments); err != nil {
				return nil, err
			}
			deployments = append(deployments, chunkDeployments...)
		}
	}
	return deployments, nil
}

func (c *ChunkedConsumer) reconstructPods(chunks []ChunkData) ([]models.PodInfo, error) {
	var pods []models.PodInfo
	for _, chunk := range chunks {
		jsonData, _ := json.Marshal(chunk.Data.Resources)
		var chunkPods []models.PodInfo
		if err := json.Unmarshal(jsonData, &chunkPods); err != nil {
			return nil, err
		}
		pods = append(pods, chunkPods...)
	}
	return pods, nil
}

func (c *ChunkedConsumer) reconstructNodes(chunks []ChunkData) ([]models.NodeInfo, error) {
	var nodes []models.NodeInfo
	for _, chunk := range chunks {
		jsonData, _ := json.Marshal(chunk.Data.Resources)
		var chunkNodes []models.NodeInfo
		if err := json.Unmarshal(jsonData, &chunkNodes); err != nil {
			return nil, err
		}
		nodes = append(nodes, chunkNodes...)
	}
	return nodes, nil
}

func (c *ChunkedConsumer) reconstructServices(chunks []ChunkData) ([]models.ServiceInfo, error) {
	var services []models.ServiceInfo
	for _, chunk := range chunks {
		jsonData, _ := json.Marshal(chunk.Data.Resources)
		var chunkServices []models.ServiceInfo
		if err := json.Unmarshal(jsonData, &chunkServices); err != nil {
			return nil, err
		}
		services = append(services, chunkServices...)
	}
	return services, nil
}

func (c *ChunkedConsumer) reconstructIngresses(chunks []ChunkData) ([]models.IngressInfo, error) {
	var ingresses []models.IngressInfo
	for _, chunk := range chunks {
		jsonData, _ := json.Marshal(chunk.Data.Resources)
		var chunkIngresses []models.IngressInfo
		if err := json.Unmarshal(jsonData, &chunkIngresses); err != nil {
			return nil, err
		}
		ingresses = append(ingresses, chunkIngresses...)
	}
	return ingresses, nil
}

func (c *ChunkedConsumer) reconstructConfigMaps(chunks []ChunkData) ([]models.ConfigMapInfo, error) {
	var configMaps []models.ConfigMapInfo
	for _, chunk := range chunks {
		jsonData, _ := json.Marshal(chunk.Data.Resources)
		var chunkConfigMaps []models.ConfigMapInfo
		if err := json.Unmarshal(jsonData, &chunkConfigMaps); err != nil {
			return nil, err
		}
		configMaps = append(configMaps, chunkConfigMaps...)
	}
	return configMaps, nil
}

func (c *ChunkedConsumer) reconstructSecrets(chunks []ChunkData) ([]models.SecretInfo, error) {
	var secrets []models.SecretInfo
	for _, chunk := range chunks {
		jsonData, _ := json.Marshal(chunk.Data.Resources)
		var chunkSecrets []models.SecretInfo
		if err := json.Unmarshal(jsonData, &chunkSecrets); err != nil {
			return nil, err
		}
		secrets = append(secrets, chunkSecrets...)
	}
	return secrets, nil
}

func (c *ChunkedConsumer) reconstructPersistentVolumes(chunks []ChunkData) ([]models.PersistentVolumeInfo, error) {
	var pvs []models.PersistentVolumeInfo
	for _, chunk := range chunks {
		jsonData, _ := json.Marshal(chunk.Data.Resources)
		var chunkPVs []models.PersistentVolumeInfo
		if err := json.Unmarshal(jsonData, &chunkPVs); err != nil {
			return nil, err
		}
		pvs = append(pvs, chunkPVs...)
	}
	return pvs, nil
}

func (c *ChunkedConsumer) reconstructPersistentVolumeClaims(chunks []ChunkData) ([]models.PersistentVolumeClaimInfo, error) {
	var pvcs []models.PersistentVolumeClaimInfo
	for _, chunk := range chunks {
		jsonData, _ := json.Marshal(chunk.Data.Resources)
		var chunkPVCs []models.PersistentVolumeClaimInfo
		if err := json.Unmarshal(jsonData, &chunkPVCs); err != nil {
			return nil, err
		}
		pvcs = append(pvcs, chunkPVCs...)
	}
	return pvcs, nil
}

// cleanupStaleSnapshots removes stale snapshot reconstructors
func (c *ChunkedConsumer) cleanupStaleSnapshots(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cutoff := time.Now().Add(-30 * time.Minute) // 30 minute timeout

			c.activeSnapshots.Range(func(key, value interface{}) bool {
				reconstructor := value.(*SnapshotReconstructor)
				if reconstructor.LastActivity.Before(cutoff) {
					c.logger.WithFields(logrus.Fields{
						"snapshot_id":   reconstructor.SnapshotID,
						"last_activity": reconstructor.LastActivity,
						"status":        reconstructor.Status,
					}).Warn("Cleaning up stale snapshot reconstructor")

					reconstructor.Status = "timeout"
					c.activeSnapshots.Delete(key)
				}
				return true
			})
		}
	}
}

// GetMetrics returns consumer metrics
func (c *ChunkedConsumer) GetMetrics() map[string]interface{} {
	activeCount := 0
	c.activeSnapshots.Range(func(key, value interface{}) bool {
		activeCount++
		return true
	})

	return map[string]interface{}{
		"messages_processed": c.messagesProcessed,
		"chunks_received":    c.chunksReceived,
		"snapshots_complete": c.snapshotsComplete,
		"active_snapshots":   activeCount,
		"last_message_time":  c.lastMessageTime,
		"consumer_group":     c.groupID,
	}
}
