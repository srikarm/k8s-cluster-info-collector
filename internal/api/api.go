package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"time"

	"github.com/gorilla/mux"
	"github.com/sirupsen/logrus"

	"k8s-cluster-info-collector/internal/database"
	"k8s-cluster-info-collector/internal/models"
	"k8s-cluster-info-collector/internal/streaming"
)

// CollectorInterface defines the methods needed from the collector
type CollectorInterface interface {
	Collect(ctx context.Context) error
}

// Server represents the REST API server
type Server struct {
	db         *database.DB
	logger     *logrus.Logger
	router     *mux.Router
	config     APIConfig
	hub        *streaming.Hub
	version    string
	commitHash string
	collector  CollectorInterface // Optional - only available in service mode
}

// APIConfig holds API server configuration
type APIConfig struct {
	Enabled bool
	Address string
	Prefix  string
}

// New creates a new API server
func New(db *database.DB, logger *logrus.Logger, config APIConfig, hub *streaming.Hub, version, commitHash string) *Server {
	return NewWithCollector(db, logger, config, hub, version, commitHash, nil)
}

// NewWithCollector creates a new API server with optional collector for triggering collections
func NewWithCollector(db *database.DB, logger *logrus.Logger, config APIConfig, hub *streaming.Hub, version, commitHash string, collector CollectorInterface) *Server {
	s := &Server{
		db:         db,
		logger:     logger,
		router:     mux.NewRouter(),
		config:     config,
		hub:        hub,
		version:    version,
		commitHash: commitHash,
		collector:  collector,
	}
	s.setupRoutes()
	return s
}

// setupRoutes configures all API routes
func (s *Server) setupRoutes() {
	prefix := s.config.Prefix
	if prefix == "" {
		prefix = "/api/v1"
	}

	api := s.router.PathPrefix(prefix).Subrouter()

	// Middleware
	api.Use(s.loggingMiddleware)
	api.Use(s.corsMiddleware)

	// Root endpoint: list available endpoints
	api.HandleFunc("/", s.rootHandler).Methods("GET")

	// Snapshots endpoints
	api.HandleFunc("/snapshots", s.getSnapshots).Methods("GET")
	api.HandleFunc("/snapshots/{id}", s.getSnapshot).Methods("GET")
	api.HandleFunc("/snapshots/latest", s.getLatestSnapshot).Methods("GET")

	// Resource endpoints
	api.HandleFunc("/deployments", s.getDeployments).Methods("GET")
	api.HandleFunc("/pods", s.getPods).Methods("GET")
	api.HandleFunc("/nodes", s.getNodes).Methods("GET")
	api.HandleFunc("/services", s.getServices).Methods("GET")
	api.HandleFunc("/ingresses", s.getIngresses).Methods("GET")
	api.HandleFunc("/configmaps", s.getConfigMaps).Methods("GET")
	api.HandleFunc("/secrets", s.getSecrets).Methods("GET")
	api.HandleFunc("/persistent-volumes", s.getPersistentVolumes).Methods("GET")
	api.HandleFunc("/persistent-volume-claims", s.getPersistentVolumeClaims).Methods("GET")

	// WebSocket streaming endpoints
	api.HandleFunc("/ws", s.handleWebSocket).Methods("GET")

	// Statistics endpoints
	api.HandleFunc("/stats", s.getStats).Methods("GET")
	api.HandleFunc("/stats/retention", s.getRetentionStats).Methods("GET")

	// Collection endpoints
	api.HandleFunc("/collect", s.triggerCollection).Methods("POST")

	// Health endpoints
	api.HandleFunc("/health", s.healthHandler).Methods("GET")
	api.HandleFunc("/healthz", s.healthHandler).Methods("GET") // Kubernetes style

	// Metrics endpoint
	api.HandleFunc("/metrics", s.metricsHandler).Methods("GET")

	// Ready endpoint (for Kubernetes readiness probe)
	api.HandleFunc("/ready", s.readyHandler).Methods("GET")

	// Version endpoint
	api.HandleFunc("/version", s.versionHandler).Methods("GET")
}

// rootHandler returns a list of available endpoints
func (s *Server) rootHandler(w http.ResponseWriter, r *http.Request) {
	endpoints := []string{
		"/snapshots",
		"/snapshots/{id}",
		"/snapshots/latest",
		"/deployments",
		"/pods",
		"/nodes",
		"/services",
		"/ingresses",
		"/configmaps",
		"/secrets",
		"/persistent-volumes",
		"/persistent-volume-claims",
		"/ws",
		"/stats",
		"/stats/retention",
		"/collect (POST)",
		"/health",
		"/healthz",
		"/metrics",
		"/ready",
		"/version",
	}
	s.writeJSON(w, map[string]interface{}{
		"service":   "k8s-cluster-info-collector API",
		"version":   s.version,
		"commit":    s.commitHash,
		"endpoints": endpoints,
	})
}

// Health handler (merged from consumer/server)
func (s *Server) healthHandler(w http.ResponseWriter, r *http.Request) {
	// Check database connectivity
	status := "healthy"
	dbStatus := "healthy"
	if err := s.db.Ping(); err != nil {
		dbStatus = "unavailable"
		status = "degraded"
	}

	description := "Kubernetes Cluster Info Collector API. Provides cluster resource, snapshot, stats, health, and metrics endpoints."

	checks := map[string]string{
		"database": dbStatus,
		"server":   "healthy",
	}

	response := map[string]interface{}{
		"status":      status,
		"timestamp":   time.Now().Format(time.RFC3339),
		"service":     "api-server",
		"description": description,
		"checks":      checks,
	}
	w.Header().Set("Content-Type", "application/json")
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	encoder.Encode(response)
}

// Metrics handler (merged from consumer/server)
func (s *Server) metricsHandler(w http.ResponseWriter, r *http.Request) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	metrics := map[string]interface{}{
		"go_version":    runtime.Version(),
		"num_goroutine": runtime.NumGoroutine(),
		"num_cpu":       runtime.NumCPU(),
		"memory": map[string]interface{}{
			"alloc_mb":       bToMb(m.Alloc),
			"total_alloc_mb": bToMb(m.TotalAlloc),
			"sys_mb":         bToMb(m.Sys),
			"heap_alloc_mb":  bToMb(m.HeapAlloc),
			"heap_sys_mb":    bToMb(m.HeapSys),
			"heap_idle_mb":   bToMb(m.HeapIdle),
			"heap_inuse_mb":  bToMb(m.HeapInuse),
			"num_gc":         m.NumGC,
		},
		"os": map[string]interface{}{
			"goos":   runtime.GOOS,
			"goarch": runtime.GOARCH,
		},
		"timestamp": time.Now().Format(time.RFC3339),
	}
	w.Header().Set("Content-Type", "application/json")
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	encoder.Encode(metrics)
}

// Ready handler (merged from consumer/server)
func (s *Server) readyHandler(w http.ResponseWriter, r *http.Request) {
	// Ready if DB is reachable
	if err := s.db.Ping(); err == nil {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ready"))
	} else {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("not ready"))
	}
}

// Version handler (merged from consumer/server)
func (s *Server) versionHandler(w http.ResponseWriter, r *http.Request) {
	version := map[string]string{
		"version":     s.version,
		"commit_hash": s.commitHash,
		"go_version":  runtime.Version(),
		"service":     "api-server",
	}
	w.Header().Set("Content-Type", "application/json")
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	encoder.Encode(version)
}

// Helper for MB conversion
func bToMb(b uint64) uint64 {
	return b / 1024 / 1024
}

// Start starts the API server
func (s *Server) Start() error {
	if !s.config.Enabled {
		s.logger.Info("API server is disabled")
		return nil
	}

	s.logger.WithField("address", s.config.Address).Info("Starting API server")
	return http.ListenAndServe(s.config.Address, s.router)
}

// Middleware functions
func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		s.logger.WithFields(logrus.Fields{
			"method":   r.Method,
			"url":      r.URL.Path,
			"duration": time.Since(start),
		}).Info("API request")
	})
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// Response helpers
func (s *Server) writeJSON(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(data); err != nil {
		s.logger.WithError(err).Error("Failed to encode JSON response")
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (s *Server) writeError(w http.ResponseWriter, message string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// API endpoint handlers
func (s *Server) getSnapshots(w http.ResponseWriter, r *http.Request) {
	limit := 50 // Default limit
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 && parsed <= 1000 {
			limit = parsed
		}
	}

	rows, err := s.db.Query(`
		SELECT id, timestamp, 
			(SELECT COUNT(*) FROM deployments WHERE snapshot_id = cs.id) as deployments,
			(SELECT COUNT(*) FROM pods WHERE snapshot_id = cs.id) as pods,
			(SELECT COUNT(*) FROM nodes WHERE snapshot_id = cs.id) as nodes,
			(SELECT COUNT(*) FROM services WHERE snapshot_id = cs.id) as services,
			(SELECT COUNT(*) FROM ingresses WHERE snapshot_id = cs.id) as ingresses,
			(SELECT COUNT(*) FROM configmaps WHERE snapshot_id = cs.id) as configmaps,
			(SELECT COUNT(*) FROM secrets WHERE snapshot_id = cs.id) as secrets,
			(SELECT COUNT(*) FROM persistent_volumes WHERE snapshot_id = cs.id) as persistent_volumes,
			(SELECT COUNT(*) FROM persistent_volume_claims WHERE snapshot_id = cs.id) as persistent_volume_claims
		FROM cluster_snapshots cs
		ORDER BY timestamp DESC
		LIMIT $1
	`, limit)
	if err != nil {
		s.logger.WithError(err).Error("Failed to query snapshots")
		s.writeError(w, "Failed to fetch snapshots", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var snapshots []map[string]interface{}
	for rows.Next() {
		var id int
		var timestamp time.Time
		var deployments, pods, nodes, services, ingresses, configmaps, secrets, pvs, pvcs int

		err := rows.Scan(&id, &timestamp, &deployments, &pods, &nodes, &services, &ingresses, &configmaps, &secrets, &pvs, &pvcs)
		if err != nil {
			s.logger.WithError(err).Error("Failed to scan snapshot row")
			continue
		}

		snapshots = append(snapshots, map[string]interface{}{
			"id":                       id,
			"timestamp":                timestamp,
			"deployments":              deployments,
			"pods":                     pods,
			"nodes":                    nodes,
			"services":                 services,
			"ingresses":                ingresses,
			"configmaps":               configmaps,
			"secrets":                  secrets,
			"persistent_volumes":       pvs,
			"persistent_volume_claims": pvcs,
		})
	}

	s.writeJSON(w, map[string]interface{}{
		"snapshots": snapshots,
		"count":     len(snapshots),
	})
}

func (s *Server) getSnapshot(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	idStr := vars["id"]

	id, err := strconv.Atoi(idStr)
	if err != nil {
		s.writeError(w, "Invalid snapshot ID", http.StatusBadRequest)
		return
	}

	var data string
	var timestamp time.Time
	err = s.db.QueryRow("SELECT timestamp, data FROM cluster_snapshots WHERE id = $1", id).Scan(&timestamp, &data)
	if err != nil {
		if err == sql.ErrNoRows {
			s.writeError(w, "Snapshot not found", http.StatusNotFound)
			return
		}
		s.logger.WithError(err).Error("Failed to query snapshot")
		s.writeError(w, "Failed to fetch snapshot", http.StatusInternalServerError)
		return
	}

	var clusterInfo models.ClusterInfo
	if err := json.Unmarshal([]byte(data), &clusterInfo); err != nil {
		s.logger.WithError(err).Error("Failed to unmarshal cluster info")
		s.writeError(w, "Failed to parse snapshot data", http.StatusInternalServerError)
		return
	}

	s.writeJSON(w, map[string]interface{}{
		"id":           id,
		"timestamp":    timestamp,
		"cluster_info": clusterInfo,
	})
}

func (s *Server) getLatestSnapshot(w http.ResponseWriter, r *http.Request) {
	var id int
	err := s.db.QueryRow("SELECT id FROM cluster_snapshots ORDER BY timestamp DESC LIMIT 1").Scan(&id)
	if err != nil {
		if err == sql.ErrNoRows {
			s.writeError(w, "No snapshots found", http.StatusNotFound)
			return
		}
		s.logger.WithError(err).Error("Failed to query latest snapshot")
		s.writeError(w, "Failed to fetch latest snapshot", http.StatusInternalServerError)
		return
	}

	// Redirect to the specific snapshot endpoint
	http.Redirect(w, r, fmt.Sprintf("%s/snapshots/%d", s.config.Prefix, id), http.StatusFound)
}

func (s *Server) getDeployments(w http.ResponseWriter, r *http.Request) {
	s.getResourceData(w, r, "deployments", "name, namespace, replicas, ready_replicas, created_time")
}

func (s *Server) getPods(w http.ResponseWriter, r *http.Request) {
	s.getResourceData(w, r, "pods", "name, namespace, phase, node_name, restart_count, created_time")
}

func (s *Server) getNodes(w http.ResponseWriter, r *http.Request) {
	s.getResourceData(w, r, "nodes", "name, ready, cpu_capacity, memory_capacity, created_time")
}

func (s *Server) getServices(w http.ResponseWriter, r *http.Request) {
	s.getResourceData(w, r, "services", "name, namespace, type, cluster_ip, created_time")
}

func (s *Server) getIngresses(w http.ResponseWriter, r *http.Request) {
	s.getResourceData(w, r, "ingresses", "name, namespace, hosts, created_time")
}

func (s *Server) getConfigMaps(w http.ResponseWriter, r *http.Request) {
	s.getResourceData(w, r, "configmaps", "name, namespace, data_keys, created_time")
}

func (s *Server) getSecrets(w http.ResponseWriter, r *http.Request) {
	s.getResourceData(w, r, "secrets", "name, namespace, type, data_keys, created_time")
}

func (s *Server) getPersistentVolumes(w http.ResponseWriter, r *http.Request) {
	s.getResourceData(w, r, "persistent_volumes", "name, capacity, access_modes, status, storage_class, created_time")
}

func (s *Server) getPersistentVolumeClaims(w http.ResponseWriter, r *http.Request) {
	s.getResourceData(w, r, "persistent_volume_claims", "name, namespace, requested_size, access_modes, status, created_time")
}

func (s *Server) getResourceData(w http.ResponseWriter, r *http.Request, table, columns string) {
	snapshotID := s.getLatestSnapshotID()
	if snapshotID == 0 {
		s.writeError(w, "No snapshots available", http.StatusNotFound)
		return
	}

	// Parse query parameters
	limit := 100
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 && parsed <= 1000 {
			limit = parsed
		}
	}

	namespace := r.URL.Query().Get("namespace")

	query := fmt.Sprintf("SELECT %s FROM %s WHERE snapshot_id = $1", columns, table)
	args := []interface{}{snapshotID}

	if namespace != "" {
		query += " AND namespace = $2"
		args = append(args, namespace)
	}

	query += fmt.Sprintf(" ORDER BY created_time DESC LIMIT %d", limit)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		s.logger.WithError(err).Error("Failed to query resource data")
		s.writeError(w, "Failed to fetch resource data", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var results []map[string]interface{}
	for rows.Next() {
		columns, err := rows.Columns()
		if err != nil {
			continue
		}

		values := make([]interface{}, len(columns))
		valuePtrs := make([]interface{}, len(columns))
		for i := range values {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			continue
		}

		result := make(map[string]interface{})
		for i, col := range columns {
			result[col] = values[i]
		}
		results = append(results, result)
	}

	s.writeJSON(w, map[string]interface{}{
		"data":  results,
		"count": len(results),
	})
}

func (s *Server) getStats(w http.ResponseWriter, r *http.Request) {
	stats := make(map[string]interface{})

	// Total snapshots
	var totalSnapshots int
	s.db.QueryRow("SELECT COUNT(*) FROM cluster_snapshots").Scan(&totalSnapshots)
	stats["total_snapshots"] = totalSnapshots

	// Latest snapshot stats
	snapshotID := s.getLatestSnapshotID()
	if snapshotID > 0 {
		latestStats := make(map[string]int)
		tables := []string{"deployments", "pods", "nodes", "services", "ingresses", "configmaps", "secrets", "persistent_volumes", "persistent_volume_claims"}

		for _, table := range tables {
			var count int
			s.db.QueryRow(fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE snapshot_id = $1", table), snapshotID).Scan(&count)
			latestStats[table] = count
		}
		stats["latest_snapshot"] = latestStats
	}

	s.writeJSON(w, stats)
}

func (s *Server) getRetentionStats(w http.ResponseWriter, r *http.Request) {
	stats := make(map[string]interface{})

	// Database size
	var dbSize string
	err := s.db.QueryRow("SELECT pg_size_pretty(pg_database_size(current_database()))").Scan(&dbSize)
	if err == nil {
		stats["database_size"] = dbSize
	}

	// Oldest and newest snapshots
	var oldest, newest time.Time
	s.db.QueryRow("SELECT MIN(timestamp), MAX(timestamp) FROM cluster_snapshots").Scan(&oldest, &newest)
	stats["oldest_snapshot"] = oldest
	stats["newest_snapshot"] = newest
	stats["retention_span"] = newest.Sub(oldest).String()

	s.writeJSON(w, stats)
}

func (s *Server) getHealth(w http.ResponseWriter, r *http.Request) {
	// Check database connectivity
	if err := s.db.Ping(); err != nil {
		s.writeError(w, "Database unavailable", http.StatusServiceUnavailable)
		return
	}

	s.writeJSON(w, map[string]string{
		"status":    "healthy",
		"timestamp": time.Now().Format(time.RFC3339),
	})
}

func (s *Server) getLatestSnapshotID() int {
	var id int
	s.db.QueryRow("SELECT id FROM cluster_snapshots ORDER BY timestamp DESC LIMIT 1").Scan(&id)
	return id
}

// handleWebSocket handles WebSocket connections
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	if s.hub == nil {
		s.writeError(w, "WebSocket streaming not enabled", http.StatusServiceUnavailable)
		return
	}

	s.hub.HandleWebSocket(w, r)
}

// BroadcastUpdate sends cluster updates to connected WebSocket clients
func (s *Server) BroadcastUpdate(data *models.ClusterInfo) {
	if s.hub != nil {
		s.hub.BroadcastClusterUpdate(data)
	}
}

// triggerCollection handles POST /collect requests to manually trigger collection
func (s *Server) triggerCollection(w http.ResponseWriter, r *http.Request) {
	if s.collector == nil {
		s.writeError(w, "Collection triggering not available - collector not initialized or not in service mode", http.StatusServiceUnavailable)
		return
	}

	s.logger.Info("Manual collection triggered via API")

	// Create a context with timeout for the collection
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// Trigger collection in a goroutine so we can respond immediately
	go func() {
		if err := s.collector.Collect(ctx); err != nil {
			s.logger.WithError(err).Error("Manual collection failed")
		} else {
			s.logger.Info("Manual collection completed successfully")
		}
	}()

	// Respond immediately
	response := map[string]interface{}{
		"message":   "Collection triggered successfully",
		"status":    "started",
		"timestamp": time.Now(),
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(response)
}
