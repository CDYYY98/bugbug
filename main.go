package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func envTruthy(value string) bool {
	value = strings.TrimSpace(value)
	return value == "1" || strings.EqualFold(value, "true") || strings.EqualFold(value, "yes") || strings.EqualFold(value, "on")
}

func main() {
	host := flag.String("host", "127.0.0.1", "监听地址")
	port := flag.Int("port", 8000, "监听端口")
	migrateOnly := flag.Bool("migrate-only", false, "apply configured PostgreSQL migrations and exit")
	verifyR2 := flag.Bool("verify-r2", false, "verify configured R2 bucket access and exit")
	smokeTestR2 := flag.Bool("smoke-test-r2", false, "upload, download, and remove an encrypted R2 artifact probe")
	opsCPAProbeHub := flag.String("ops-cpa-probe-hub", "", "ops: probe CPA auth-files for hub public id and exit")
	opsRepushOrder := flag.String("ops-repush-order", "", "ops: push pickup order public id to hub and exit")
	opsRepushHub := flag.String("ops-repush-hub", "", "ops: hub public id for -ops-repush-order")
	localHubPreviewFile := flag.String("local-hub-preview-file", "", "本机只读 Hub 预览快照 JSON（仅允许监听 localhost）")
	exportLocalHubPreview := flag.String("export-local-hub-preview", "", "导出脱敏 Hub 容量快照到 JSON 文件；使用 - 表示 stdout")
	localHubPreviewCustomer := flag.String("local-hub-preview-customer", "", "导出 Hub 快照时的客户登录名或邮箱")
	localHubPreviewHub := flag.String("local-hub-preview-hub", "", "导出 Hub 快照时指定的 Hub ID（多 Hub 时必填）")
	localHubPreviewTimeout := flag.Duration("local-hub-preview-timeout", 20*time.Second, "读取 Hub 快照的最长时间")
	flag.Parse()
	var err error
	if strings.TrimSpace(*localHubPreviewFile) != "" && strings.TrimSpace(*exportLocalHubPreview) != "" {
		log.Fatal("-local-hub-preview-file 与 -export-local-hub-preview 不能同时使用")
	}
	localHubPreview, err := loadLocalHubPreviewForListen(*host, *localHubPreviewFile)
	if err != nil {
		log.Fatal(err)
	}
	if strings.TrimSpace(*exportLocalHubPreview) != "" {
		if strings.TrimSpace(*localHubPreviewCustomer) == "" {
			log.Fatal("-export-local-hub-preview requires -local-hub-preview-customer")
		}
		if *localHubPreviewTimeout <= 0 || *localHubPreviewTimeout > time.Minute {
			log.Fatal("-local-hub-preview-timeout 必须在 0 到 1 分钟之间")
		}
		databaseURL := strings.TrimSpace(os.Getenv("CODEXFLOW_DATABASE_URL"))
		if databaseURL == "" {
			log.Fatal("-export-local-hub-preview requires CODEXFLOW_DATABASE_URL")
		}
		if strings.TrimSpace(os.Getenv("CODEXFLOW_MASTER_KEY")) == "" {
			if _, statErr := os.Stat(filepath.Join("runs", "go", ".master-key")); statErr != nil {
				log.Fatal("导出 Hub 快照需要已配置的 CODEXFLOW_MASTER_KEY 或现有 runs/go/.master-key；拒绝创建新密钥")
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), *localHubPreviewTimeout)
		defer cancel()
		database, openErr := OpenSupplyPostgres(ctx, databaseURL)
		if openErr != nil {
			log.Fatal(openErr)
		}
		defer database.Close()
		repository := NewCustomerRepository(database)
		snapshot, exportErr := repository.BuildLocalHubPreviewSnapshot(ctx, *localHubPreviewCustomer, *localHubPreviewHub, time.Now(), nil)
		if exportErr != nil {
			log.Fatal(exportErr)
		}
		if writeErr := writeLocalHubPreviewSnapshot(snapshot, *exportLocalHubPreview); writeErr != nil {
			log.Fatal(writeErr)
		}
		return
	}
	opsMode := strings.TrimSpace(*opsCPAProbeHub) != "" || strings.TrimSpace(*opsRepushOrder) != ""

	projectDir, err := os.Getwd()
	if err != nil {
		log.Fatal(err)
	}
	projectDir, err = filepath.Abs(projectDir)
	if err != nil {
		log.Fatal(err)
	}
	var store *Store
	if localHubPreview == nil {
		store, err = OpenStore(projectDir)
		if err != nil {
			log.Fatal(err)
		}
		defer store.Close()
	}
	var supplyDatabase *SupplyPostgres
	databaseURL := strings.TrimSpace(os.Getenv("CODEXFLOW_DATABASE_URL"))
	if localHubPreview != nil && databaseURL != "" {
		log.Printf("本机 Hub 预览忽略 CODEXFLOW_DATABASE_URL；不会连接生产 PostgreSQL")
		databaseURL = ""
	}
	allowNoDatabase := envTruthy(os.Getenv("CODEXFLOW_ALLOW_NO_DATABASE"))
	if databaseURL != "" {
		supplyDatabase, err = OpenSupplyPostgres(context.Background(), databaseURL)
		if err != nil {
			log.Fatal(err)
		}
		defer supplyDatabase.Close()
		if os.Getenv("CODEXFLOW_APPLY_MIGRATIONS") == "1" || *migrateOnly {
			if err := supplyDatabase.ApplyMigrations(context.Background()); err != nil {
				log.Fatal(err)
			}
			log.Printf("Supply PostgreSQL migrations applied")
		}
		if err := supplyDatabase.ValidateRequiredSchema(context.Background()); err != nil {
			log.Fatal(err)
		}
		log.Printf("Required PostgreSQL schema verified")
		if agentSystemEnabled() {
			if err := supplyDatabase.ValidateAgentRateInvariants(context.Background()); err != nil {
				log.Fatal(err)
			}
			log.Printf("Agent rate invariants verified")
		}
		if copied, err := BackfillPersonSub2Secrets(context.Background(), supplyDatabase, store); err != nil {
			log.Fatal(err)
		} else if copied > 0 {
			log.Printf("Backfilled %d person-scoped sub2 secrets from legacy workspace keys", copied)
		}
		log.Printf("Supply PostgreSQL connected")
		if *migrateOnly {
			return
		}
	} else if localHubPreview == nil && !*verifyR2 && !*smokeTestR2 && !opsMode && !allowNoDatabase {
		// Customer/agent APIs require PostgreSQL; starting without it yields opaque 503s.
		log.Fatal("CODEXFLOW_DATABASE_URL is required (set CODEXFLOW_ALLOW_NO_DATABASE=1 only for non-portal local tooling)")
	}
	if *migrateOnly {
		log.Fatal("-migrate-only requires CODEXFLOW_DATABASE_URL")
	}
	if opsMode {
		if supplyDatabase == nil {
			log.Fatal("ops mode requires CODEXFLOW_DATABASE_URL")
		}
		customers := NewCustomerRepository(supplyDatabase).WithStore(store)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		if hub := strings.TrimSpace(*opsCPAProbeHub); hub != "" {
			if err := runOpsCPAProbe(ctx, customers, hub); err != nil {
				log.Fatal(err)
			}
		}
		if order := strings.TrimSpace(*opsRepushOrder); order != "" {
			if err := runOpsRepushPickup(ctx, customers, order, strings.TrimSpace(*opsRepushHub)); err != nil {
				log.Fatal(err)
			}
		}
		return
	}
	if *verifyR2 {
		artifactStore, err := NewR2ArtifactStoreFromEnvironment(context.Background())
		if err != nil {
			log.Fatal(err)
		}
		if err := artifactStore.Check(context.Background()); err != nil {
			log.Fatal(err)
		}
		log.Printf("R2 artifact bucket access verified")
		return
	}
	if *smokeTestR2 {
		artifactStore, err := NewR2ArtifactStoreFromEnvironment(context.Background())
		if err != nil {
			log.Fatal(err)
		}
		artifactKey, err := ArtifactEncryptionKeyFromEnvironment()
		if err != nil {
			log.Fatal(err)
		}
		if err := SmokeTestR2ArtifactStore(context.Background(), artifactStore, artifactKey); err != nil {
			log.Fatal(err)
		}
		log.Printf("R2 encrypted artifact upload, download, and cleanup verified")
		return
	}
	if localHubPreview == nil {
		if imported, err := ImportExistingSub2Files(context.Background(), store, projectDir); err != nil {
			log.Printf("导入历史 sub2 失败: %v", err)
		} else if imported > 0 {
			log.Printf("已载入 %d 条历史 sub2 授权记录", imported)
		}
	}
	var server *Server
	if localHubPreview != nil {
		server, err = NewLocalHubPreviewServer(*localHubPreview)
	} else {
		server, err = NewServer(store, supplyDatabase)
	}
	if err != nil {
		log.Fatal(err)
	}
	defer server.Close()
	address := fmt.Sprintf("%s:%d", *host, *port)
	if localHubPreview != nil {
		log.Printf("Local read-only Hub preview: http://%s/?local_hub_preview=1", address)
	}
	log.Printf("build_markers team_1h_ttl_clamp sub2_fp_lockstep_upsert ar_finish_on_completed_push_fail ar_schedule_soft_capacity ar_idempotency_last_exec hub_push_ignore_shelf_ttl ar_running_settle ar_settle_harden sweep_interval_fix ar_pipeline_decoupled ar_fixed_schedule_catchup")
	log.Printf("Codex Flow Go 已启动: http://%s", address)
	httpServer := &http.Server{
		Addr:              address,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	if err := httpServer.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}
