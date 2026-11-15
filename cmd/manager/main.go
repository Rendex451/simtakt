package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"

	"aura-mngr/internal/api"
	"aura-mngr/internal/config"
	"aura-mngr/internal/gpu"
	"aura-mngr/internal/k8s"
	"aura-mngr/internal/k8s/podspec"
	"aura-mngr/internal/logger"
	"aura-mngr/internal/repository"
	"aura-mngr/internal/service/asset"
	"aura-mngr/internal/service/auth"
	"aura-mngr/internal/service/instance"
	"aura-mngr/internal/service/job"
	"aura-mngr/internal/service/project"
	"aura-mngr/internal/service/snapshot"
	"aura-mngr/internal/storage/s3"
	"aura-mngr/pkg/placement"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[FATAL] invalid configuration: %v\n", err)
		os.Exit(1)
	}

	logger.Setup(cfg.LogLevel)
	slog.Info("configuration loaded",
		slog.String("namespace", cfg.Namespace),
		slog.Int("gpu_slots", cfg.GPUSlots),
		slog.String("placement_strategy", cfg.PlacementStrategy),
		slog.String("kit_cache_mode", cfg.KitCacheMode),
	)

	ctx := context.Background()
	pool, err := repository.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		slog.Error("failed to open database", slog.Any("error", err))
		os.Exit(1)
	}
	defer pool.Close()
	if err := repository.Migrate(ctx, pool); err != nil {
		slog.Error("failed to migrate database", slog.Any("error", err))
		os.Exit(1)
	}
	slog.Info("database ready")

	store, err := s3.New(s3.Options{
		Endpoint:       cfg.S3Endpoint,
		PublicEndpoint: cfg.S3PublicEndpoint,
		AccessKey:      cfg.S3AccessKey,
		SecretKey:      cfg.S3SecretKey,
	})
	if err != nil {
		slog.Error("failed to create s3 client", slog.Any("error", err))
		os.Exit(1)
	}
	if err := store.CheckBuckets(ctx, s3.BucketAssets, s3.BucketSnapshots, s3.BucketCode, s3.BucketRuns); err != nil {
		slog.Error("s3 buckets are not available", slog.Any("error", err))
		os.Exit(1)
	}
	slog.Info("s3 ready", slog.String("endpoint", cfg.S3Endpoint))

	kube, restCfg, err := k8s.NewClient(cfg.Kubeconfig)
	if err != nil {
		slog.Error("failed to create kubernetes client", slog.Any("error", err))
		os.Exit(1)
	}
	kubeCache := k8s.NewCache(kube, cfg.Namespace, 10*time.Minute)

	strategy, err := placement.New(cfg.PlacementStrategy)
	if err != nil {
		slog.Error("invalid placement strategy", slog.Any("error", err))
		os.Exit(1)
	}
	gpuRecords := repository.NewGPUs(pool, cfg.GPUSlots)
	allocator := gpu.NewAllocator(gpuRecords, kubeCache.Pods(), kubeCache.Nodes(), strategy, cfg.ReservationTTL)

	// Карты обнаруживаются на каждой готовой GPU-ноде: обработчик, подписанный
	// до старта кэша, получает и ноды, которые уже есть в кластере.
	nodeDiscovery := gpu.NewNodeDiscovery(&gpu.Discoverer{
		Kube:      kube,
		Namespace: cfg.Namespace,
		Image:     cfg.IsaacSimImage,
		Store:     gpuRecords,
		Logs:      gpu.PodLogs(kube),
		Timeout:   3 * time.Minute,
		Interval:  2 * time.Second,
	}, 5)
	if err := kubeCache.OnNode(nodeDiscovery.Handler()); err != nil {
		slog.Error("failed to subscribe to node events", slog.Any("error", err))
		os.Exit(1)
	}
	go nodeDiscovery.Run(ctx)
	assets := asset.New(store)
	jobs := job.New(kube, repository.NewJobs(pool), allocator, assets, store, repository.NewEvents(pool), job.Config{
		Namespace: cfg.Namespace, IsaacLabImage: cfg.IsaacLabImage, RcloneImage: cfg.RcloneImage,
	})
	if err := kubeCache.OnPod(jobs.Handler()); err != nil {
		slog.Error("failed to subscribe to training pods", "error", err)
		os.Exit(1)
	}
	if err := kubeCache.OnJob(jobs.Handler()); err != nil {
		slog.Error("failed to subscribe to training jobs", "error", err)
		os.Exit(1)
	}
	snapshotRepo := repository.NewSnapshots(pool)
	instances := instance.New(kube, kubeCache.Pods(), allocator, assets, snapshot.NewResolver(snapshotRepo, store, cfg.IsaacSimVersion),
		repository.NewEvents(pool), instance.Config{
			Namespace:     cfg.Namespace,
			IsaacSimImage: cfg.IsaacSimImage,
			RcloneImage:   cfg.RcloneImage,
			IsaacSimUID:   cfg.IsaacSimUID,
			KitCacheMode:  cfg.KitCacheMode,
			PodTimeout:    2 * time.Minute,
		})
	// Резерв снимается, как только его под появился в кэше; смена статуса
	// инстанса пишется в журнал событий.
	if err := kubeCache.OnPod(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { observePod(allocator, obj) },
		UpdateFunc: func(oldObj, newObj any) {
			observePod(allocator, newObj)
			oldPod, ok1 := oldObj.(*corev1.Pod)
			newPod, ok2 := newObj.(*corev1.Pod)
			if ok1 && ok2 {
				instances.OnPodUpdate(oldPod, newPod)
			}
		},
		DeleteFunc: func(obj any) {
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			if pod, ok := obj.(*corev1.Pod); ok {
				instances.OnPodDelete(pod)
			}
		},
	}); err != nil {
		slog.Error("failed to subscribe to pod events", slog.Any("error", err))
		os.Exit(1)
	}

	if err := kubeCache.Start(ctx); err != nil {
		slog.Error("failed to start kubernetes cache", slog.Any("error", err))
		os.Exit(1)
	}
	if err := jobs.Restore(ctx); err != nil {
		slog.Error("failed to restore training reservations", "error", err)
		os.Exit(1)
	}
	go jobs.Run(ctx)
	nodes, err := kubeCache.Nodes().List(labels.Everything())
	if err != nil {
		slog.Error("failed to list gpu nodes", slog.Any("error", err))
		os.Exit(1)
	}
	for _, n := range nodes {
		slog.Info("gpu node found", slog.String("node", n.Name), slog.Bool("ready", k8s.NodeReady(n)))
	}
	slog.Info("kubernetes cache synced", slog.Int("gpu_nodes", len(nodes)))

	authSvc, err := auth.New(ctx, repository.NewUsers(pool), cfg.AdminPassword, cfg.JWTSecret)
	if err != nil {
		slog.Error("failed to initialize auth", slog.Any("error", err))
		os.Exit(1)
	}
	snapshots := snapshot.New(instances, k8s.NewExecutor(restCfg, kube), store, snapshotRepo, repository.NewEvents(pool),
		snapshot.Config{Namespace: cfg.Namespace, IsaacSimVersion: cfg.IsaacSimVersion})
	projects := project.New(repository.NewProjects(pool), store, jobs, cfg.IsaacLabImage)
	playbacks := project.NewPlayback(projects, instances, k8s.NewExecutor(restCfg, kube), cfg.IsaacSimVersion, cfg.IsaacSimImage)
	go playbacks.Run(ctx)
	srv := api.NewServer(api.Deps{
		Projects: projects, Playbacks: playbacks, Pods: kubeCache.Pods(),
		Diagnostics: func() any {
			pods, _ := kubeCache.Pods().List(labels.Everything())
			containers := []map[string]any{}
			for _, p := range pods {
				for _, cs := range append(p.Status.InitContainerStatuses, p.Status.ContainerStatuses...) {
					containers = append(containers, map[string]any{"pod": p.Name, "kind": p.Labels[podspec.LabelKind], "id": p.Labels[podspec.LabelID], "container": cs.Name, "image": cs.Image, "image_id": cs.ImageID, "ready": cs.Ready})
				}
			}
			return map[string]any{"isaac_sim_image": cfg.IsaacSimImage, "isaac_lab_image": cfg.IsaacLabImage, "isaac_sim_version": cfg.IsaacSimVersion, "containers": containers}
		},
		Auth:      authSvc,
		Nodes:     kubeCache.Nodes(),
		GPUs:      allocator,
		Discovery: nodeDiscovery,
		Instances: instances,
		Assets:    assets,
		Snapshots: snapshots,
		Jobs:      jobs,
		Codes:     job.NewCode(store),
	})

	slog.Info("manager started", slog.Int("port", 8080))
	if err := http.ListenAndServe(":8080", srv.Router()); err != nil {
		slog.Error("manager startup failed", slog.Any("error", err))
		os.Exit(1)
	}
}

func observePod(a *gpu.Allocator, obj any) {
	if p, ok := obj.(*corev1.Pod); ok {
		a.ObservePod(p)
	}
}
