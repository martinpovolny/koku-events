package main

import (
	"fmt"
	"math"
	"math/rand"
	"sort"
	"time"

	"github.com/osac-project/cost-event-consumer/internal/osacmetering"
	"github.com/shopspring/decimal"
)

// Config controls realistic multi-service + MaaS CloudEvent generation.
type Config struct {
	From               time.Time
	To                 time.Time
	EmitTime           time.Time // CloudEvent envelope timestamp (defaults to now UTC so ingestion freshness checks pass)
	Seed               int64
	IncludeCorrections bool
}

// TenantDef describes a demo enterprise tenant.
type TenantDef struct {
	ID     string
	Name   string
	Labels map[string]string
}

// ProjectDef describes a demo project belonging to a tenant.
type ProjectDef struct {
	ID         string
	Name       string
	TenantID   string
	Env        string
	CostCenter string
	Team       string
}

// CatalogItemDef describes a SKU seeded in inventory_catalog_item.
type CatalogItemDef struct {
	ID          string
	ItemType    string
	Name        string
	Title       string
	Description string
	Template    string
	Published   bool
}

// InstanceTypeDef describes a compute sizing flavor seeded in inventory_instance_type.
type InstanceTypeDef struct {
	ID        string
	Name      string
	Cores     int
	MemoryGiB int
}

// RateDef describes a seeded pricing rate in cost-event-consumer.
type RateDef struct {
	ResourceType string
	CatalogItem  string
	InstanceType string
	MeterName    string
	KokuMetric   string
	CostType     string
	PricePerUnit decimal.Decimal
	Currency     string
	Description  string
}

// QuotaDef describes a seeded monthly spend/usage quota.
type QuotaDef struct {
	Name         string
	TenantID     string
	ProjectID    string
	ResourceType string
	MeterName    string
	LimitValue   float64
	Unit         string
	Policy       string
}

// WalletDef describes a seeded prepaid credit wallet.
type WalletDef struct {
	ID               string
	TenantID         string
	ProjectID        string
	Balance          float64
	ReferenceBalance float64
}

// InfraResource describes a long-lived OSAC infrastructure resource.
type InfraResource struct {
	ID           string
	Name         string
	ResourceType string
	Meter        string
	Component    string
	Unit         string
	TenantID     string
	ProjectID    string
	CatalogItem  string
	InstanceType string
	ClusterID    string
	Deployment   string
	App          string
	Cores        int
	MemoryGiB    int
	SizeGiB      float64 // for volumes
	BaseDailyGiB float64 // for NAT gateway egress
	StartDay     int     // 0-based offset from Config.From (simulates mid-period provisioning)
	DutyWeekday  float64 // 0..1 fraction of 24h active on weekdays
	DutyWeekend  float64 // 0..1 fraction of 24h active on weekends
	IntervalsDay int     // heartbeats per day (1 or 4)
}

// MaaSModelDef describes an inference model offered via MaaS.
type MaaSModelDef struct {
	ID          string
	Name        string
	ModelName   string
	CatalogItem string
	Provider    string
	Family      string
	Deployment  string
}

// MaaSWorkload describes a realistic (user, project, model) inference traffic pattern.
type MaaSWorkload struct {
	TenantID         string
	ProjectID        string
	UserID           string
	App              string
	Model            MaaSModelDef
	BaseInTokensDay  float64 // baseline daily prompt tokens at start of range
	OutRatio         float64 // completion tokens / prompt tokens
	AvgTokensPerReq  float64
	MonthlyGrowth    float64 // e.g. 0.22 = +22% per 30 days
	WeekendFactor    float64 // e.g. 0.35 = 35% of weekday volume on Sat/Sun
	BurstChance      float64 // probability of a 1.8x-2.8x eval/traffic spike day
	StartDay         int     // optional launch offset
	RampMultiplierAt int     // optional day offset where adoption jumps 1.5x
}

// Summary aggregates generated event counts and estimated spend for dry-run & tests.
type Summary struct {
	TotalEvents       int
	CorrectionEvents  int
	ByServiceCount    map[string]int
	ByMonthCost       map[string]decimal.Decimal
	ByServiceCost     map[string]decimal.Decimal
	ByTenantCost      map[string]decimal.Decimal
	TotalEstimatedUSD decimal.Decimal
}

func perHour(usd float64) decimal.Decimal {
	return decimal.NewFromFloat(usd).Div(decimal.NewFromInt(3600)).Round(10)
}

func perMillion(usd float64) decimal.Decimal {
	return decimal.NewFromFloat(usd).Div(decimal.NewFromInt(1_000_000)).Round(10)
}

func perThousand(usd float64) decimal.Decimal {
	return decimal.NewFromFloat(usd).Div(decimal.NewFromInt(1_000)).Round(10)
}

func perGiBMonth(usd float64) decimal.Decimal {
	return decimal.NewFromFloat(usd).Div(decimal.NewFromInt(30 * 86400)).Round(10)
}

// DemoTenants returns the 4 enterprise tenants.
func DemoTenants() []TenantDef {
	return []TenantDef{
		{ID: "acme-ai-platform", Name: "Acme AI Platform", Labels: map[string]string{"tier": "enterprise", "business_unit": "ai-products"}},
		{ID: "globex-finserv", Name: "Globex Financial Services", Labels: map[string]string{"tier": "enterprise", "business_unit": "financial-services"}},
		{ID: "initech-research", Name: "Initech R&D Labs", Labels: map[string]string{"tier": "growth", "business_unit": "research"}},
		{ID: "platform-shared", Name: "Shared Platform Services", Labels: map[string]string{"tier": "standard", "business_unit": "core-platform"}},
	}
}

// DemoProjects returns the 9 projects across the 4 tenants.
func DemoProjects() []ProjectDef {
	return []ProjectDef{
		{ID: "prod-llm-serving", Name: "Production LLM Serving", TenantID: "acme-ai-platform", Env: "prod", CostCenter: "CC-1042", Team: "ai-platform"},
		{ID: "customer-support-bot", Name: "Customer Support Copilot", TenantID: "acme-ai-platform", Env: "prod", CostCenter: "CC-1045", Team: "cx-engineering"},
		{ID: "model-eval", Name: "Model Evaluation & Red-Teaming", TenantID: "acme-ai-platform", Env: "staging", CostCenter: "CC-1042", Team: "ai-safety"},
		{ID: "risk-analytics", Name: "Real-Time Risk Analytics", TenantID: "globex-finserv", Env: "prod", CostCenter: "CC-2088", Team: "quant-risk"},
		{ID: "trading-clusters", Name: "Low-Latency Trading Clusters", TenantID: "globex-finserv", Env: "prod", CostCenter: "CC-2090", Team: "core-trading"},
		{ID: "compliance-batch", Name: "Regulatory Compliance Batch", TenantID: "globex-finserv", Env: "prod", CostCenter: "CC-2095", Team: "regtech"},
		{ID: "gpu-training", Name: "Foundation Model Fine-Tuning", TenantID: "initech-research", Env: "prod", CostCenter: "CC-3015", Team: "ml-research"},
		{ID: "dev-sandbox", Name: "Developer Sandbox", TenantID: "initech-research", Env: "dev", CostCenter: "CC-3020", Team: "developer-exp"},
		{ID: "shared-infra", Name: "Shared Ingress & Platform Ops", TenantID: "platform-shared", Env: "prod", CostCenter: "CC-4100", Team: "sre-platform"},
	}
}

// DemoCatalogItems returns realistic catalog SKUs across compute, clusters, bare metal, storage, network, and MaaS.
func DemoCatalogItems() []CatalogItemDef {
	return []CatalogItemDef{
		{ID: "vm-general-4c-16g", ItemType: "compute_instance", Name: "vm-general-4c-16g", Title: "General Purpose VM (4 vCPU, 16 GiB)", Description: "Balanced RHEL 9 VM for API and web tiers", Template: "osac.templates.vm_general", Published: true},
		{ID: "vm-memory-8c-64g", ItemType: "compute_instance", Name: "vm-memory-8c-64g", Title: "Memory-Optimized VM (8 vCPU, 64 GiB)", Description: "High-memory VM for analytics and caching", Template: "osac.templates.vm_memory", Published: true},
		{ID: "vm-gpu-a100-1x", ItemType: "compute_instance", Name: "vm-gpu-a100-1x", Title: "GPU Inference VM (1x NVIDIA A100 80GB)", Description: "Single-GPU accelerated VM for vLLM inference & eval", Template: "osac.templates.vm_gpu_a100", Published: true},
		{ID: "ocp-standard-ha", ItemType: "cluster_order", Name: "ocp-standard-ha", Title: "Managed OpenShift HA Cluster", Description: "Multi-AZ OpenShift control plane for production services", Template: "osac.templates.ocp_ha", Published: true},
		{ID: "ocp-ai-inference", ItemType: "cluster_order", Name: "ocp-ai-inference", Title: "Managed OpenShift AI Cluster", Description: "OpenShift AI cluster with GPU operator and KServe", Template: "osac.templates.ocp_ai", Published: true},
		{ID: "bm-h100-8x-node", ItemType: "bare_metal_instance", Name: "bm-h100-8x-node", Title: "Bare Metal 8x NVIDIA H100 Training Node", Description: "Dedicated NVLink 8x H100 bare-metal server for fine-tuning", Template: "osac.templates.bm_h100", Published: true},
		{ID: "bm-compute-64c-256g", ItemType: "bare_metal_instance", Name: "bm-compute-64c-256g", Title: "Bare Metal Compute Node (64c, 256 GiB)", Description: "Dedicated bare-metal compute host for low-latency workloads", Template: "osac.templates.bm_compute", Published: true},
		{ID: "vol-nvme-tier1", ItemType: "volume", Name: "vol-nvme-tier1", Title: "Tier-1 NVMe Block Volume", Description: "High-IOPS NVMe storage for databases and model weights", Template: "osac.templates.vol_nvme", Published: true},
		{ID: "vol-ssd-standard", ItemType: "volume", Name: "vol-ssd-standard", Title: "Standard SSD Block Volume", Description: "General-purpose replicated SSD block storage", Template: "osac.templates.vol_ssd", Published: true},
		{ID: "eip-static", ItemType: "external_ip", Name: "eip-static", Title: "Static Public IPv4 Address", Description: "Dedicated external IP allocation", Template: "osac.templates.eip", Published: true},
		{ID: "nat-egress", ItemType: "nat_gateway", Name: "nat-egress", Title: "Managed NAT Gateway Egress", Description: "Outbound data transfer through managed NAT gateway", Template: "osac.templates.nat", Published: true},
		{ID: "maas-claude-sonnet-4", ItemType: "maas_inference", Name: "maas-claude-sonnet-4", Title: "MaaS Claude Sonnet 4", Description: "Frontier reasoning & coding model via MaaS gateway", Template: "osac.templates.maas_frontier", Published: true},
		{ID: "maas-llama-3-3-70b", ItemType: "maas_inference", Name: "maas-llama-3-3-70b", Title: "MaaS Llama 3.3 70B Instruct", Description: "Self-hosted vLLM 70B general-purpose enterprise model", Template: "osac.templates.maas_vllm", Published: true},
		{ID: "maas-granite-3-1-8b", ItemType: "maas_inference", Name: "maas-granite-3-1-8b", Title: "MaaS IBM Granite 3.1 8B Code", Description: "Fast, low-cost code-assist and internal automation model", Template: "osac.templates.maas_vllm", Published: true},
		{ID: "maas-mistral-large-2", ItemType: "maas_inference", Name: "maas-mistral-large-2", Title: "MaaS Mistral Large 2", Description: "Multilingual reasoning model for compliance and finance", Template: "osac.templates.maas_vllm", Published: true},
	}
}

// DemoInstanceTypes returns realistic compute flavors.
func DemoInstanceTypes() []InstanceTypeDef {
	return []InstanceTypeDef{
		{ID: "std-4c-16g", Name: "Standard 4 vCPU / 16 GiB", Cores: 4, MemoryGiB: 16},
		{ID: "mem-8c-64g", Name: "Memory 8 vCPU / 64 GiB", Cores: 8, MemoryGiB: 64},
		{ID: "gpu-a100-8c-80g", Name: "GPU A100 8 vCPU / 80 GiB VRAM", Cores: 8, MemoryGiB: 80},
		{ID: "bm-64c-256g", Name: "Bare Metal 64c / 256 GiB", Cores: 64, MemoryGiB: 256},
		{ID: "bm-h100-8x", Name: "Bare Metal 8x H100 640 GiB VRAM", Cores: 128, MemoryGiB: 1024},
	}
}

// DemoRates returns realistic per-SKU and fallback rates.
func DemoRates() []RateDef {
	return []RateDef{
		// Compute Instances (OSAC v1 meter: compute, unit: seconds)
		{ResourceType: "compute_instance", CatalogItem: "vm-general-4c-16g", MeterName: "compute", KokuMetric: "vm_cost_per_hour", CostType: "Infrastructure", PricePerUnit: perHour(0.22), Currency: "USD", Description: "General Purpose VM ($0.22/hr)"},
		{ResourceType: "compute_instance", CatalogItem: "vm-memory-8c-64g", MeterName: "compute", KokuMetric: "vm_cost_per_hour", CostType: "Infrastructure", PricePerUnit: perHour(0.64), Currency: "USD", Description: "Memory-Optimized VM ($0.64/hr)"},
		{ResourceType: "compute_instance", CatalogItem: "vm-gpu-a100-1x", MeterName: "compute", KokuMetric: "vm_cost_per_hour", CostType: "Infrastructure", PricePerUnit: perHour(3.60), Currency: "USD", Description: "1x A100 GPU VM ($3.60/hr)"},
		{ResourceType: "compute_instance", MeterName: "compute", KokuMetric: "vm_cost_per_hour", CostType: "Infrastructure", PricePerUnit: perHour(0.25), Currency: "USD", Description: "Default VM compute fallback ($0.25/hr)"},

		// Managed OpenShift Clusters (OSAC v1 meter: control_plane, unit: seconds)
		{ResourceType: "cluster_order", CatalogItem: "ocp-standard-ha", MeterName: "control_plane", KokuMetric: "cluster_cost_per_hour", CostType: "Infrastructure", PricePerUnit: perHour(0.85), Currency: "USD", Description: "Managed OpenShift HA ($0.85/hr)"},
		{ResourceType: "cluster_order", CatalogItem: "ocp-ai-inference", MeterName: "control_plane", KokuMetric: "cluster_cost_per_hour", CostType: "Infrastructure", PricePerUnit: perHour(2.10), Currency: "USD", Description: "Managed OpenShift AI ($2.10/hr)"},
		{ResourceType: "cluster_order", MeterName: "control_plane", KokuMetric: "cluster_cost_per_hour", CostType: "Infrastructure", PricePerUnit: perHour(1.00), Currency: "USD", Description: "Default cluster control plane fallback ($1.00/hr)"},

		// Bare Metal Instances (OSAC v1 meter: allocation, unit: seconds)
		{ResourceType: "bare_metal_instance", CatalogItem: "bm-h100-8x-node", MeterName: "allocation", KokuMetric: "node_cost_per_hour", CostType: "Infrastructure", PricePerUnit: perHour(18.50), Currency: "USD", Description: "Bare Metal 8x H100 Node ($18.50/hr)"},
		{ResourceType: "bare_metal_instance", CatalogItem: "bm-compute-64c-256g", MeterName: "allocation", KokuMetric: "node_cost_per_hour", CostType: "Infrastructure", PricePerUnit: perHour(2.60), Currency: "USD", Description: "Bare Metal 64c Compute Node ($2.60/hr)"},
		{ResourceType: "bare_metal_instance", MeterName: "allocation", KokuMetric: "node_cost_per_hour", CostType: "Infrastructure", PricePerUnit: perHour(3.00), Currency: "USD", Description: "Default bare metal fallback ($3.00/hr)"},

		// Volumes (OSAC v1 meter: capacity, unit: gibibyte_second)
		{ResourceType: "volume", CatalogItem: "vol-nvme-tier1", MeterName: "capacity", KokuMetric: "storage_gb_usage_per_month", CostType: "Infrastructure", PricePerUnit: perGiBMonth(0.18), Currency: "USD", Description: "Tier-1 NVMe Storage ($0.18/GiB-month)"},
		{ResourceType: "volume", CatalogItem: "vol-ssd-standard", MeterName: "capacity", KokuMetric: "storage_gb_usage_per_month", CostType: "Infrastructure", PricePerUnit: perGiBMonth(0.08), Currency: "USD", Description: "Standard SSD Storage ($0.08/GiB-month)"},
		{ResourceType: "volume", MeterName: "capacity", KokuMetric: "storage_gb_usage_per_month", CostType: "Infrastructure", PricePerUnit: perGiBMonth(0.10), Currency: "USD", Description: "Default volume capacity fallback ($0.10/GiB-month)"},

		// Network (external_ip allocation & nat_gateway consumption)
		{ResourceType: "external_ip", CatalogItem: "eip-static", MeterName: "allocation", CostType: "Infrastructure", PricePerUnit: perHour(0.01), Currency: "USD", Description: "Static External IP ($0.01/hr)"},
		{ResourceType: "external_ip", MeterName: "allocation", CostType: "Infrastructure", PricePerUnit: perHour(0.01), Currency: "USD", Description: "Default External IP fallback ($0.01/hr)"},
		{ResourceType: "nat_gateway", CatalogItem: "nat-egress", MeterName: "consumption", CostType: "Infrastructure", PricePerUnit: decimal.NewFromFloat(0.045).Round(10), Currency: "USD", Description: "NAT Gateway Egress ($0.045/GiB)"},
		{ResourceType: "nat_gateway", MeterName: "consumption", CostType: "Infrastructure", PricePerUnit: decimal.NewFromFloat(0.045).Round(10), Currency: "USD", Description: "Default NAT Gateway Egress fallback ($0.045/GiB)"},

		// MaaS Inference (OSAC v1 resource_type: maas_inference, Supplementary)
		{ResourceType: "maas_inference", CatalogItem: "maas-claude-sonnet-4", MeterName: "maas_tokens_in", CostType: "Supplementary", PricePerUnit: perMillion(3.00), Currency: "USD", Description: "Claude Sonnet 4 prompt tokens ($3.00/1M)"},
		{ResourceType: "maas_inference", CatalogItem: "maas-claude-sonnet-4", MeterName: "maas_tokens_out", CostType: "Supplementary", PricePerUnit: perMillion(15.00), Currency: "USD", Description: "Claude Sonnet 4 completion tokens ($15.00/1M)"},
		{ResourceType: "maas_inference", CatalogItem: "maas-claude-sonnet-4", MeterName: "maas_requests", CostType: "Supplementary", PricePerUnit: perThousand(0.25), Currency: "USD", Description: "Claude Sonnet 4 gateway requests ($0.25/1K)"},

		{ResourceType: "maas_inference", CatalogItem: "maas-llama-3-3-70b", MeterName: "maas_tokens_in", CostType: "Supplementary", PricePerUnit: perMillion(0.60), Currency: "USD", Description: "Llama 3.3 70B prompt tokens ($0.60/1M)"},
		{ResourceType: "maas_inference", CatalogItem: "maas-llama-3-3-70b", MeterName: "maas_tokens_out", CostType: "Supplementary", PricePerUnit: perMillion(1.80), Currency: "USD", Description: "Llama 3.3 70B completion tokens ($1.80/1M)"},
		{ResourceType: "maas_inference", CatalogItem: "maas-llama-3-3-70b", MeterName: "maas_requests", CostType: "Supplementary", PricePerUnit: perThousand(0.10), Currency: "USD", Description: "Llama 3.3 70B gateway requests ($0.10/1K)"},

		{ResourceType: "maas_inference", CatalogItem: "maas-granite-3-1-8b", MeterName: "maas_tokens_in", CostType: "Supplementary", PricePerUnit: perMillion(0.15), Currency: "USD", Description: "IBM Granite 3.1 8B prompt tokens ($0.15/1M)"},
		{ResourceType: "maas_inference", CatalogItem: "maas-granite-3-1-8b", MeterName: "maas_tokens_out", CostType: "Supplementary", PricePerUnit: perMillion(0.45), Currency: "USD", Description: "IBM Granite 3.1 8B completion tokens ($0.45/1M)"},
		{ResourceType: "maas_inference", CatalogItem: "maas-granite-3-1-8b", MeterName: "maas_requests", CostType: "Supplementary", PricePerUnit: perThousand(0.05), Currency: "USD", Description: "IBM Granite 3.1 8B gateway requests ($0.05/1K)"},

		{ResourceType: "maas_inference", CatalogItem: "maas-mistral-large-2", MeterName: "maas_tokens_in", CostType: "Supplementary", PricePerUnit: perMillion(2.00), Currency: "USD", Description: "Mistral Large 2 prompt tokens ($2.00/1M)"},
		{ResourceType: "maas_inference", CatalogItem: "maas-mistral-large-2", MeterName: "maas_tokens_out", CostType: "Supplementary", PricePerUnit: perMillion(6.00), Currency: "USD", Description: "Mistral Large 2 completion tokens ($6.00/1M)"},
		{ResourceType: "maas_inference", CatalogItem: "maas-mistral-large-2", MeterName: "maas_requests", CostType: "Supplementary", PricePerUnit: perThousand(0.15), Currency: "USD", Description: "Mistral Large 2 gateway requests ($0.15/1K)"},

		// Fallback MaaS rates
		{ResourceType: "maas_inference", MeterName: "maas_tokens_in", CostType: "Supplementary", PricePerUnit: perMillion(1.00), Currency: "USD", Description: "Default MaaS prompt tokens ($1.00/1M)"},
		{ResourceType: "maas_inference", MeterName: "maas_tokens_out", CostType: "Supplementary", PricePerUnit: perMillion(3.00), Currency: "USD", Description: "Default MaaS completion tokens ($3.00/1M)"},
		{ResourceType: "maas_inference", MeterName: "maas_requests", CostType: "Supplementary", PricePerUnit: perThousand(0.10), Currency: "USD", Description: "Default MaaS requests ($0.10/1K)"},
	}
}

// DemoModels returns the 4 MaaS models.
func DemoModels() []MaaSModelDef {
	return []MaaSModelDef{
		{ID: "model-claude-sonnet-4", Name: "Claude Sonnet 4", ModelName: "claude-sonnet-4", CatalogItem: "maas-claude-sonnet-4", Provider: "anthropic", Family: "claude", Deployment: "us-east-1"},
		{ID: "model-llama-3-3-70b", Name: "Llama 3.3 70B Instruct", ModelName: "meta-llama/llama-3.3-70b-instruct", CatalogItem: "maas-llama-3-3-70b", Provider: "vllm", Family: "llama", Deployment: "ai-dc1"},
		{ID: "model-granite-3-1-8b", Name: "IBM Granite 3.1 8B Code", ModelName: "ibm/granite-3.1-8b-code", CatalogItem: "maas-granite-3-1-8b", Provider: "vllm", Family: "granite", Deployment: "ai-dc1"},
		{ID: "model-mistral-large-2", Name: "Mistral Large 2", ModelName: "mistralai/mistral-large-2", CatalogItem: "maas-mistral-large-2", Provider: "vllm", Family: "mistral", Deployment: "eu-central-1"},
	}
}

// DemoInfraResources returns the realistic OSAC infrastructure estate.
func DemoInfraResources() []InfraResource {
	return []InfraResource{
		// Compute Instances (VMs)
		{ID: "vm-llm-gateway-01", Name: "llm-gateway-01", ResourceType: osacmetering.ResourceTypeComputeInstance, Meter: "compute", Component: "compute", Unit: "seconds", TenantID: "acme-ai-platform", ProjectID: "prod-llm-serving", CatalogItem: "vm-general-4c-16g", InstanceType: "std-4c-16g", Deployment: "us-east-1", App: "maas-gateway", Cores: 4, MemoryGiB: 16, DutyWeekday: 1.0, DutyWeekend: 1.0, IntervalsDay: 4},
		{ID: "vm-vllm-gpu-01", Name: "vllm-worker-a100-01", ResourceType: osacmetering.ResourceTypeComputeInstance, Meter: "compute", Component: "compute", Unit: "seconds", TenantID: "acme-ai-platform", ProjectID: "prod-llm-serving", CatalogItem: "vm-gpu-a100-1x", InstanceType: "gpu-a100-8c-80g", ClusterID: "ocp-ai-inference-01", Deployment: "ai-dc1", App: "vllm-serving", Cores: 8, MemoryGiB: 80, DutyWeekday: 1.0, DutyWeekend: 0.92, IntervalsDay: 4},
		{ID: "vm-vllm-gpu-02", Name: "vllm-worker-a100-02", ResourceType: osacmetering.ResourceTypeComputeInstance, Meter: "compute", Component: "compute", Unit: "seconds", TenantID: "acme-ai-platform", ProjectID: "prod-llm-serving", CatalogItem: "vm-gpu-a100-1x", InstanceType: "gpu-a100-8c-80g", ClusterID: "ocp-ai-inference-01", Deployment: "ai-dc1", App: "vllm-serving", Cores: 8, MemoryGiB: 80, StartDay: 35, DutyWeekday: 1.0, DutyWeekend: 0.85, IntervalsDay: 4},
		{ID: "vm-gpu-eval-01", Name: "redteam-eval-gpu-01", ResourceType: osacmetering.ResourceTypeComputeInstance, Meter: "compute", Component: "compute", Unit: "seconds", TenantID: "acme-ai-platform", ProjectID: "model-eval", CatalogItem: "vm-gpu-a100-1x", InstanceType: "gpu-a100-8c-80g", Deployment: "ai-dc1", App: "eval-harness", Cores: 8, MemoryGiB: 80, DutyWeekday: 0.55, DutyWeekend: 0.15, IntervalsDay: 4},
		{ID: "vm-risk-cache-01", Name: "risk-memcache-01", ResourceType: osacmetering.ResourceTypeComputeInstance, Meter: "compute", Component: "compute", Unit: "seconds", TenantID: "globex-finserv", ProjectID: "risk-analytics", CatalogItem: "vm-memory-8c-64g", InstanceType: "mem-8c-64g", Deployment: "us-east-1", App: "risk-engine", Cores: 8, MemoryGiB: 64, DutyWeekday: 1.0, DutyWeekend: 0.80, IntervalsDay: 4},
		{ID: "vm-sandbox-dev-01", Name: "dev-workstation-01", ResourceType: osacmetering.ResourceTypeComputeInstance, Meter: "compute", Component: "compute", Unit: "seconds", TenantID: "initech-research", ProjectID: "dev-sandbox", CatalogItem: "vm-general-4c-16g", InstanceType: "std-4c-16g", Deployment: "eu-central-1", App: "dev-env", Cores: 4, MemoryGiB: 16, DutyWeekday: 0.45, DutyWeekend: 0.05, IntervalsDay: 4},
		{ID: "vm-shared-bastion-01", Name: "platform-ops-01", ResourceType: osacmetering.ResourceTypeComputeInstance, Meter: "compute", Component: "compute", Unit: "seconds", TenantID: "platform-shared", ProjectID: "shared-infra", CatalogItem: "vm-general-4c-16g", InstanceType: "std-4c-16g", Deployment: "us-east-1", App: "platform-ops", Cores: 4, MemoryGiB: 16, DutyWeekday: 1.0, DutyWeekend: 1.0, IntervalsDay: 4},

		// Managed OpenShift Clusters
		{ID: "ocp-ai-inference-01", Name: "ocp-ai-inference-01", ResourceType: osacmetering.ResourceTypeClusterOrder, Meter: "control_plane", Component: "control_plane", Unit: "seconds", TenantID: "acme-ai-platform", ProjectID: "prod-llm-serving", CatalogItem: "ocp-ai-inference", ClusterID: "ocp-ai-inference-01", Deployment: "ai-dc1", App: "openshift-ai", DutyWeekday: 1.0, DutyWeekend: 1.0, IntervalsDay: 4},
		{ID: "ocp-trading-us-01", Name: "ocp-trading-us-01", ResourceType: osacmetering.ResourceTypeClusterOrder, Meter: "control_plane", Component: "control_plane", Unit: "seconds", TenantID: "globex-finserv", ProjectID: "trading-clusters", CatalogItem: "ocp-standard-ha", ClusterID: "ocp-trading-us-01", Deployment: "us-east-1", App: "trading-platform", DutyWeekday: 1.0, DutyWeekend: 1.0, IntervalsDay: 4},
		{ID: "ocp-research-eu-01", Name: "ocp-research-eu-01", ResourceType: osacmetering.ResourceTypeClusterOrder, Meter: "control_plane", Component: "control_plane", Unit: "seconds", TenantID: "initech-research", ProjectID: "gpu-training", CatalogItem: "ocp-ai-inference", ClusterID: "ocp-research-eu-01", Deployment: "eu-central-1", App: "ml-platform", StartDay: 15, DutyWeekday: 1.0, DutyWeekend: 1.0, IntervalsDay: 4},

		// Bare Metal Nodes
		{ID: "bm-h100-8x-01", Name: "h100-training-node-01", ResourceType: osacmetering.ResourceTypeBareMetalInstance, Meter: "allocation", Component: "bare_metal", Unit: "seconds", TenantID: "initech-research", ProjectID: "gpu-training", CatalogItem: "bm-h100-8x-node", InstanceType: "bm-h100-8x", Deployment: "ai-dc1", App: "foundation-training", DutyWeekday: 0.58, DutyWeekend: 0.30, IntervalsDay: 4},
		{ID: "bm-trading-64c-01", Name: "trading-engine-bm-01", ResourceType: osacmetering.ResourceTypeBareMetalInstance, Meter: "allocation", Component: "bare_metal", Unit: "seconds", TenantID: "globex-finserv", ProjectID: "trading-clusters", CatalogItem: "bm-compute-64c-256g", InstanceType: "bm-64c-256g", Deployment: "us-east-1", App: "order-router", DutyWeekday: 1.0, DutyWeekend: 0.90, IntervalsDay: 4},

		// Block Storage Volumes (capacity in gibibyte_second = size_gib * 86400)
		{ID: "vol-model-weights-01", Name: "nvme-model-weights-01", ResourceType: osacmetering.ResourceTypeVolume, Meter: "capacity", Component: "volume", Unit: "gibibyte_second", TenantID: "acme-ai-platform", ProjectID: "prod-llm-serving", CatalogItem: "vol-nvme-tier1", Deployment: "ai-dc1", App: "vllm-serving", SizeGiB: 4096, DutyWeekday: 1.0, DutyWeekend: 1.0, IntervalsDay: 1},
		{ID: "vol-training-ckpt-01", Name: "nvme-checkpoints-01", ResourceType: osacmetering.ResourceTypeVolume, Meter: "capacity", Component: "volume", Unit: "gibibyte_second", TenantID: "initech-research", ProjectID: "gpu-training", CatalogItem: "vol-nvme-tier1", Deployment: "ai-dc1", App: "foundation-training", SizeGiB: 8192, DutyWeekday: 1.0, DutyWeekend: 1.0, IntervalsDay: 1},
		{ID: "vol-risk-archive-01", Name: "ssd-risk-archive-01", ResourceType: osacmetering.ResourceTypeVolume, Meter: "capacity", Component: "volume", Unit: "gibibyte_second", TenantID: "globex-finserv", ProjectID: "compliance-batch", CatalogItem: "vol-ssd-standard", Deployment: "us-east-1", App: "compliance-lake", SizeGiB: 6144, DutyWeekday: 1.0, DutyWeekend: 1.0, IntervalsDay: 1},
		{ID: "vol-shared-registry-01", Name: "ssd-container-registry-01", ResourceType: osacmetering.ResourceTypeVolume, Meter: "capacity", Component: "volume", Unit: "gibibyte_second", TenantID: "platform-shared", ProjectID: "shared-infra", CatalogItem: "vol-ssd-standard", Deployment: "us-east-1", App: "image-registry", SizeGiB: 2048, DutyWeekday: 1.0, DutyWeekend: 1.0, IntervalsDay: 1},

		// Network (External IPs + NAT Gateway Egress)
		{ID: "eip-acme-ingress-01", Name: "acme-api-eip-01", ResourceType: osacmetering.ResourceTypeExternalIP, Meter: "allocation", Component: "external_ip", Unit: "seconds", TenantID: "acme-ai-platform", ProjectID: "prod-llm-serving", CatalogItem: "eip-static", Deployment: "us-east-1", App: "maas-gateway", DutyWeekday: 1.0, DutyWeekend: 1.0, IntervalsDay: 1},
		{ID: "eip-shared-ingress-01", Name: "shared-edge-eip-01", ResourceType: osacmetering.ResourceTypeExternalIP, Meter: "allocation", Component: "external_ip", Unit: "seconds", TenantID: "platform-shared", ProjectID: "shared-infra", CatalogItem: "eip-static", Deployment: "us-east-1", App: "edge-ingress", DutyWeekday: 1.0, DutyWeekend: 1.0, IntervalsDay: 1},
		{ID: "nat-acme-egress-01", Name: "acme-nat-gw-01", ResourceType: osacmetering.ResourceTypeNATGateway, Meter: "consumption", Component: "egress", Unit: "gibibytes", TenantID: "acme-ai-platform", ProjectID: "prod-llm-serving", CatalogItem: "nat-egress", Deployment: "us-east-1", App: "maas-gateway", BaseDailyGiB: 420, DutyWeekday: 1.0, DutyWeekend: 0.45, IntervalsDay: 1},
		{ID: "nat-globex-egress-01", Name: "globex-nat-gw-01", ResourceType: osacmetering.ResourceTypeNATGateway, Meter: "consumption", Component: "egress", Unit: "gibibytes", TenantID: "globex-finserv", ProjectID: "risk-analytics", CatalogItem: "nat-egress", Deployment: "us-east-1", App: "risk-engine", BaseDailyGiB: 310, DutyWeekday: 1.0, DutyWeekend: 0.25, IntervalsDay: 1},
	}
}

// DemoMaaSWorkloads returns 10 realistic MaaS inference workloads spanning 4 models, 4 tenants, and 8 users.
func DemoMaaSWorkloads() []MaaSWorkload {
	m := DemoModels()
	claude, llama, granite, mistral := m[0], m[1], m[2], m[3]
	return []MaaSWorkload{
		// Acme AI Platform — primary MaaS consumer
		{TenantID: "acme-ai-platform", ProjectID: "prod-llm-serving", UserID: "sarah.chen", App: "enterprise-assistant", Model: claude, BaseInTokensDay: 16_000_000, OutRatio: 0.32, AvgTokensPerReq: 3800, MonthlyGrowth: 0.24, WeekendFactor: 0.40, BurstChance: 0.12, RampMultiplierAt: 42},
		{TenantID: "acme-ai-platform", ProjectID: "customer-support-bot", UserID: "support-bot-svc", App: "support-copilot", Model: llama, BaseInTokensDay: 55_000_000, OutRatio: 0.28, AvgTokensPerReq: 2200, MonthlyGrowth: 0.28, WeekendFactor: 0.55, BurstChance: 0.15},
		{TenantID: "acme-ai-platform", ProjectID: "customer-support-bot", UserID: "support-bot-svc", App: "escalation-triage", Model: claude, BaseInTokensDay: 7_500_000, OutRatio: 0.35, AvgTokensPerReq: 4100, MonthlyGrowth: 0.20, WeekendFactor: 0.50, BurstChance: 0.10, StartDay: 18},
		{TenantID: "acme-ai-platform", ProjectID: "model-eval", UserID: "marcus.reed", App: "benchmark-suite", Model: claude, BaseInTokensDay: 6_500_000, OutRatio: 0.40, AvgTokensPerReq: 5200, MonthlyGrowth: 0.18, WeekendFactor: 0.15, BurstChance: 0.22},
		{TenantID: "acme-ai-platform", ProjectID: "model-eval", UserID: "marcus.reed", App: "benchmark-suite", Model: llama, BaseInTokensDay: 22_000_000, OutRatio: 0.35, AvgTokensPerReq: 3100, MonthlyGrowth: 0.18, WeekendFactor: 0.15, BurstChance: 0.20},

		// Globex Financial Services — risk & compliance AI
		{TenantID: "globex-finserv", ProjectID: "risk-analytics", UserID: "priya.patel", App: "credit-analyst-ai", Model: claude, BaseInTokensDay: 11_000_000, OutRatio: 0.30, AvgTokensPerReq: 4600, MonthlyGrowth: 0.22, WeekendFactor: 0.18, BurstChance: 0.14},
		{TenantID: "globex-finserv", ProjectID: "compliance-batch", UserID: "batch-eval-svc", App: "filing-summarizer", Model: mistral, BaseInTokensDay: 28_000_000, OutRatio: 0.26, AvgTokensPerReq: 6400, MonthlyGrowth: 0.16, WeekendFactor: 0.30, BurstChance: 0.18},

		// Initech R&D Labs — research & code generation
		{TenantID: "initech-research", ProjectID: "gpu-training", UserID: "david.kim", App: "synthetic-data-gen", Model: llama, BaseInTokensDay: 34_000_000, OutRatio: 0.45, AvgTokensPerReq: 3600, MonthlyGrowth: 0.25, WeekendFactor: 0.45, BurstChance: 0.16},
		{TenantID: "initech-research", ProjectID: "dev-sandbox", UserID: "elena.novak", App: "ide-copilot", Model: granite, BaseInTokensDay: 24_000_000, OutRatio: 0.38, AvgTokensPerReq: 1800, MonthlyGrowth: 0.20, WeekendFactor: 0.12, BurstChance: 0.10},

		// Shared Platform Services — internal dev copilot
		{TenantID: "platform-shared", ProjectID: "shared-infra", UserID: "code-assist-svc", App: "org-code-copilot", Model: granite, BaseInTokensDay: 48_000_000, OutRatio: 0.34, AvgTokensPerReq: 1900, MonthlyGrowth: 0.30, WeekendFactor: 0.15, BurstChance: 0.10},
	}
}

// DemoQuotas returns realistic monthly quotas for koku-events operational views.
func DemoQuotas() []QuotaDef {
	return []QuotaDef{
		{Name: "Acme Monthly Spend Cap", TenantID: "acme-ai-platform", MeterName: "monthly_spend", LimitValue: 35000, Unit: "USD", Policy: "warn"},
		{Name: "Acme Prod LLM Token Quota", TenantID: "acme-ai-platform", ProjectID: "prod-llm-serving", ResourceType: "maas_inference", MeterName: "maas_tokens_in", LimitValue: 1_500_000_000, Unit: "tokens", Policy: "warn"},
		{Name: "Globex Monthly Spend Cap", TenantID: "globex-finserv", MeterName: "monthly_spend", LimitValue: 25000, Unit: "USD", Policy: "warn"},
		{Name: "Initech Research Spend Cap", TenantID: "initech-research", MeterName: "monthly_spend", LimitValue: 18000, Unit: "USD", Policy: "deny"},
	}
}

// DemoWallets returns realistic prepaid wallets for koku-events operational views.
func DemoWallets() []WalletDef {
	return []WalletDef{
		{ID: "wallet-acme-ai", TenantID: "acme-ai-platform", Balance: 150000, ReferenceBalance: 150000},
		{ID: "wallet-globex-finserv", TenantID: "globex-finserv", Balance: 100000, ReferenceBalance: 100000},
		{ID: "wallet-initech-rd", TenantID: "initech-research", Balance: 75000, ReferenceBalance: 75000},
	}
}

func projectLookup() map[string]ProjectDef {
	m := make(map[string]ProjectDef)
	for _, p := range DemoProjects() {
		m[p.ID] = p
	}
	return m
}

func rateLookup() map[string]RateDef {
	m := make(map[string]RateDef)
	for _, r := range DemoRates() {
		key := r.ResourceType + "|" + r.CatalogItem + "|" + r.MeterName
		m[key] = r
	}
	return m
}

func findDemoRate(rates map[string]RateDef, resourceType, catalogItem, meterName string) (RateDef, bool) {
	if r, ok := rates[resourceType+"|"+catalogItem+"|"+meterName]; ok {
		return r, true
	}
	r, ok := rates[resourceType+"||"+meterName]
	return r, ok
}

// GenerateEvents builds the deterministic, realistic CloudEvent dataset for [From, To] (inclusive UTC days).
func GenerateEvents(cfg Config) ([]osacmetering.CloudEventEnvelope, Summary) {
	fromDay := time.Date(cfg.From.UTC().Year(), cfg.From.UTC().Month(), cfg.From.UTC().Day(), 0, 0, 0, 0, time.UTC)
	toDay := time.Date(cfg.To.UTC().Year(), cfg.To.UTC().Month(), cfg.To.UTC().Day(), 0, 0, 0, 0, time.UTC)
	if toDay.Before(fromDay) {
		return nil, Summary{}
	}
	emitTime := cfg.EmitTime.UTC()
	if emitTime.IsZero() {
		emitTime = time.Now().UTC().Truncate(time.Second)
	}
	emitTimeStr := emitTime.Format(time.RFC3339)

	rng := rand.New(rand.NewSource(cfg.Seed))
	projects := projectLookup()
	rates := rateLookup()
	infra := DemoInfraResources()
	maas := DemoMaaSWorkloads()

	sum := Summary{
		ByServiceCount: make(map[string]int),
		ByMonthCost:    make(map[string]decimal.Decimal),
		ByServiceCost:  make(map[string]decimal.Decimal),
		ByTenantCost:   make(map[string]decimal.Decimal),
	}

	var events []osacmetering.CloudEventEnvelope
	seq := 0

	recordCost := func(day time.Time, service, tenant, catalog, meter string, qty decimal.Decimal) {
		sum.TotalEvents++
		sum.ByServiceCount[service]++
		if rate, ok := findDemoRate(rates, service, catalog, meter); ok {
			cost := qty.Mul(rate.PricePerUnit)
			ym := day.Format("2006-01")
			sum.ByMonthCost[ym] = sum.ByMonthCost[ym].Add(cost)
			sum.ByServiceCost[service] = sum.ByServiceCost[service].Add(cost)
			sum.ByTenantCost[tenant] = sum.ByTenantCost[tenant].Add(cost)
			sum.TotalEstimatedUSD = sum.TotalEstimatedUSD.Add(cost)
		}
	}

	totalDays := int(toDay.Sub(fromDay).Hours()/24) + 1

	for dayIdx := 0; dayIdx < totalDays; dayIdx++ {
		day := fromDay.AddDate(0, 0, dayIdx)
		isWeekend := day.Weekday() == time.Saturday || day.Weekday() == time.Sunday

		// 1. OSAC Infrastructure Heartbeats (all 6 resource types)
		for _, res := range infra {
			if dayIdx < res.StartDay {
				continue
			}
			proj := projects[res.ProjectID]
			duty := res.DutyWeekday
			if isWeekend {
				duty = res.DutyWeekend
			}

			intervals := res.IntervalsDay
			if intervals <= 0 {
				intervals = 1
			}
			intervalDur := 24 * time.Hour / time.Duration(intervals)

			for slot := 0; slot < intervals; slot++ {
				slotStart := day.Add(time.Duration(slot) * intervalDur)
				slotEnd := slotStart.Add(intervalDur)
				if slotEnd.After(emitTime) {
					continue
				}

				var qtyVal float64
				switch res.ResourceType {
				case osacmetering.ResourceTypeVolume:
					qtyVal = res.SizeGiB * 86400.0
				case osacmetering.ResourceTypeNATGateway:
					jitter := 0.80 + rng.Float64()*0.45
					growth := 1.0 + 0.14*float64(dayIdx)/30.0
					qtyVal = math.Round(res.BaseDailyGiB*duty*jitter*growth*100) / 100
				default:
					// Time-based resource (seconds).
					slotSecs := intervalDur.Seconds()
					if duty >= 0.999 {
						qtyVal = slotSecs
					} else {
						jitter := 0.82 + rng.Float64()*0.36
						active := duty * jitter
						if active > 1.0 {
							active = 1.0
						}
						if active < 0.05 {
							active = 0.05
						}
						qtyVal = math.Round(slotSecs * active)
					}
				}
				if qtyVal <= 0 {
					continue
				}

				seq++
				qty := decimal.NewFromFloat(qtyVal).Round(4)
				dims := map[string]string{
					"catalog":     res.CatalogItem,
					"deployment":  res.Deployment,
					"env":         proj.Env,
					"cost_center": proj.CostCenter,
					"team":        proj.Team,
					"app":         res.App,
				}
				if res.InstanceType != "" {
					dims["instance_type"] = res.InstanceType
				}
				if res.ClusterID != "" {
					dims["cluster_id"] = res.ClusterID
				}

				ev := osacmetering.CloudEventEnvelope{
					SpecVersion:     osacmetering.CloudEventVersionV1,
					ID:              fmt.Sprintf("demo-hb-%s-%06d", day.Format("20060102"), seq),
					Source:          "osac-metering/demo-generator",
					Type:            osacmetering.EventTypeHeartbeat,
					DataContentType: osacmetering.ApplicationJSON,
					Time:            emitTimeStr,
					Subject:         res.ID,
					ResourceID:      res.ID,
					ResourceType:    res.ResourceType,
					Tenant:          res.TenantID,
					Project:         res.ProjectID,
					Data: osacmetering.UsageData{
						SchemaVersion: osacmetering.ContractVersion,
						TenantID:      res.TenantID,
						ProjectID:     res.ProjectID,
						ResourceType:  res.ResourceType,
						ResourceID:    res.ID,
						Meter:         res.Meter,
						Component:     res.Component,
						HeartbeatTime: slotEnd.Format(time.RFC3339),
						Usage: osacmetering.UsageInterval{
							Semantics: osacmetering.UsageSemanticsInterval,
							From:      slotStart.Format(time.RFC3339),
							To:        slotEnd.Format(time.RFC3339),
							Quantity:  qty.String(),
							Unit:      res.Unit,
							Precision: "exact",
						},
						BillingDimensions: dims,
					},
				}
				events = append(events, ev)
				recordCost(day, res.ResourceType, res.TenantID, res.CatalogItem, res.Meter, qty)
			}
		}

		// 2. MaaS Inference Usage Events (osac.inference.usage.v1)
		for _, wl := range maas {
			if dayIdx < wl.StartDay {
				continue
			}
			proj := projects[wl.ProjectID]
			growth := math.Pow(1.0+wl.MonthlyGrowth, float64(dayIdx)/30.0)
			if wl.RampMultiplierAt > 0 && dayIdx >= wl.RampMultiplierAt {
				growth *= 1.45
			}
			dayMult := 1.0
			if isWeekend {
				dayMult = wl.WeekendFactor
			}
			if rng.Float64() < wl.BurstChance {
				dayMult *= 1.65 + rng.Float64()*0.85
			}
			jitter := 0.85 + rng.Float64()*0.30

			tokensIn := math.Round(wl.BaseInTokensDay * growth * dayMult * jitter)
			if tokensIn < 1000 {
				tokensIn = 1000
			}
			outJitter := 0.88 + rng.Float64()*0.24
			tokensOut := math.Round(tokensIn * wl.OutRatio * outJitter)
			requests := math.Round((tokensIn + tokensOut) / wl.AvgTokensPerReq)
			if requests < 1 {
				requests = 1
			}

			periodStart := day.Add(8 * time.Hour)
			periodEnd := day.Add(22 * time.Hour)
			if periodEnd.After(emitTime) {
				if !day.Before(time.Date(emitTime.Year(), emitTime.Month(), emitTime.Day(), 0, 0, 0, 0, time.UTC)) && emitTime.Sub(day) < time.Hour {
					continue
				}
				periodStart = day
				periodEnd = emitTime
			}

			baseDims := map[string]string{
				"catalog":      wl.Model.CatalogItem,
				"model":        wl.Model.ModelName,
				"model_family": wl.Model.Family,
				"provider":     wl.Model.Provider,
				"user_id":      wl.UserID,
				"deployment":   wl.Model.Deployment,
				"env":          proj.Env,
				"cost_center":  proj.CostCenter,
				"team":         proj.Team,
				"app":          wl.App,
			}

			meters := []struct {
				name string
				unit string
				qty  float64
			}{
				{"maas_tokens_in", "tokens", tokensIn},
				{"maas_tokens_out", "tokens", tokensOut},
				{"maas_requests", "requests", requests},
			}

			for _, mt := range meters {
				seq++
				qty := decimal.NewFromFloat(mt.qty).Round(0)
				dims := make(map[string]string, len(baseDims))
				for k, v := range baseDims {
					dims[k] = v
				}
				ev := osacmetering.CloudEventEnvelope{
					SpecVersion:     osacmetering.CloudEventVersionV1,
					ID:              fmt.Sprintf("demo-maas-%s-%06d", day.Format("20060102"), seq),
					Source:          "maas-gateway/demo-generator",
					Type:            osacmetering.EventTypeInferenceUsage,
					DataContentType: osacmetering.ApplicationJSON,
					Time:            emitTimeStr,
					Subject:         wl.Model.ID,
					ResourceID:      wl.Model.ID,
					ResourceType:    osacmetering.ResourceTypeMaaSInference,
					Tenant:          wl.TenantID,
					Project:         wl.ProjectID,
					Data: osacmetering.UsageData{
						SchemaVersion: osacmetering.ContractVersion,
						TenantID:      wl.TenantID,
						ProjectID:     wl.ProjectID,
						ResourceType:  osacmetering.ResourceTypeMaaSInference,
						ResourceID:    wl.Model.ID,
						Meter:         mt.name,
						Component:     "inference",
						Usage: osacmetering.UsageInterval{
							Semantics: osacmetering.UsageSemanticsDelta,
							From:      periodStart.Format(time.RFC3339),
							To:        periodEnd.Format(time.RFC3339),
							Quantity:  qty.String(),
							Unit:      mt.unit,
						},
						BillingDimensions: dims,
					},
				}
				events = append(events, ev)
				recordCost(day, osacmetering.ResourceTypeMaaSInference, wl.TenantID, wl.Model.CatalogItem, mt.name, qty)
			}
		}
	}

	// 3. Optional signed backdated correction intervals (IQ-4 / D9 showcase).
	if cfg.IncludeCorrections && totalDays >= 20 {
		corrSpecs := []struct {
			dayOffset int
			res       InfraResource
			qtySecs   int64
			reason    string
		}{
			{dayOffset: totalDays - 15, res: infra[3], qtySecs: -7200, reason: "preemption_credit"},
			{dayOffset: totalDays - 5, res: infra[10], qtySecs: -3600, reason: "maintenance_credit"},
		}
		for _, cs := range corrSpecs {
			if cs.dayOffset < 0 || cs.dayOffset >= totalDays {
				continue
			}
			day := fromDay.AddDate(0, 0, cs.dayOffset)
			if day.Add(18 * time.Hour).After(emitTime) {
				continue
			}
			proj := projects[cs.res.ProjectID]
			seq++
			qty := decimal.NewFromInt(cs.qtySecs)
			dims := map[string]string{
				"catalog":           cs.res.CatalogItem,
				"instance_type":     cs.res.InstanceType,
				"deployment":        cs.res.Deployment,
				"env":               proj.Env,
				"cost_center":       proj.CostCenter,
				"team":              proj.Team,
				"app":               cs.res.App,
				"correction_reason": cs.reason,
			}
			ev := osacmetering.CloudEventEnvelope{
				SpecVersion:     osacmetering.CloudEventVersionV1,
				ID:              fmt.Sprintf("demo-corr-%s-%06d", day.Format("20060102"), seq),
				Source:          "osac-metering/demo-generator",
				Type:            osacmetering.EventTypeHeartbeat,
				DataContentType: osacmetering.ApplicationJSON,
				Time:            emitTimeStr,
				Subject:         cs.res.ID,
				ResourceID:      cs.res.ID,
				ResourceType:    cs.res.ResourceType,
				Tenant:          cs.res.TenantID,
				Project:         cs.res.ProjectID,
				Data: osacmetering.UsageData{
					SchemaVersion: osacmetering.ContractVersion,
					TenantID:      cs.res.TenantID,
					ProjectID:     cs.res.ProjectID,
					ResourceType:  cs.res.ResourceType,
					ResourceID:    cs.res.ID,
					Meter:         cs.res.Meter,
					Component:     cs.res.Component,
					HeartbeatTime: day.Add(18 * time.Hour).Format(time.RFC3339),
					Usage: osacmetering.UsageInterval{
						Semantics: osacmetering.UsageSemanticsInterval,
						From:      day.Add(12 * time.Hour).Format(time.RFC3339),
						To:        day.Add(18 * time.Hour).Format(time.RFC3339),
						Quantity:  qty.String(),
						Unit:      cs.res.Unit,
						Precision: "exact",
					},
					BillingDimensions: dims,
				},
			}
			events = append(events, ev)
			sum.CorrectionEvents++
			recordCost(day, cs.res.ResourceType, cs.res.TenantID, cs.res.CatalogItem, cs.res.Meter, qty)
		}
	}

	return events, sum
}

// SortedKeys returns map keys in deterministic lexicographical order.
func SortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
