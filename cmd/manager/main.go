package main

import (
	"flag"
	"os"

	"github.com/gin-gonic/gin"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"

	ggtabsv1alpha1 "github.com/example/ggtabs/api/v1alpha1"
	"github.com/example/ggtabs/controllers"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(ggtabsv1alpha1.AddToScheme(scheme))
}

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	var devMode bool
	var tabcNodeImage string

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8082", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false, "Enable leader election for controller manager.")
	flag.BoolVar(&devMode, "dev", false, "Run in development mode with Gin debug.")
	flag.StringVar(&tabcNodeImage, "tabc-node-image", "", "image used for managed tabc-node pods (defaults to $POD_IMAGE, i.e. this controller's own image)")
	flag.Parse()

	// Single-artifact default: the controller and tabc-node share one image.
	if tabcNodeImage == "" {
		tabcNodeImage = os.Getenv("POD_IMAGE")
	}

	ctrl.SetLogger(zap.New(zap.UseDevMode(devMode)))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: server.Options{
			BindAddress: metricsAddr,
		},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "ggtabs-leader-election",
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	clientset, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to create clientset")
		os.Exit(1)
	}

	if err = (&controllers.GgtabsClusterReconciler{
		Client:        mgr.GetClient(),
		Clientset:     clientset,
		Scheme:        mgr.GetScheme(),
		TabcNodeImage: tabcNodeImage,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "GgtabsCluster")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	// Start Gin HTTP server for API endpoints in a goroutine
	go func() {
		gin.SetMode(gin.ReleaseMode)
		if devMode {
			gin.SetMode(gin.DebugMode)
		}
		r := gin.Default()
		r.GET("/healthz", func(c *gin.Context) {
			c.JSON(200, gin.H{"status": "ok"})
		})
		r.GET("/readyz", func(c *gin.Context) {
			c.JSON(200, gin.H{"status": "ready"})
		})
		// API endpoints for dynamic RPC server list
		r.GET("/api/v1/rpc-backends", func(c *gin.Context) {
			// This would list all RPC backends from all GgtabsClusters
			c.JSON(200, gin.H{"backends": []string{}})
		})
		setupLog.Info("Starting HTTP server", "addr", ":8080")
		if err := r.Run(":8080"); err != nil {
			setupLog.Error(err, "HTTP server failed")
		}
	}()

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
