package initwirepod

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	chipperpb "github.com/digital-dream-labs/api/go/chipperpb"
	"github.com/digital-dream-labs/api/go/jdocspb"
	"github.com/digital-dream-labs/api/go/tokenpb"
	"github.com/digital-dream-labs/hugh/log"
	"github.com/kercre123/wire-pod/chipper/pkg/logger"
	"github.com/kercre123/wire-pod/chipper/pkg/mdnshandler"
	chipperserver "github.com/kercre123/wire-pod/chipper/pkg/servers/chipper"
	jdocsserver "github.com/kercre123/wire-pod/chipper/pkg/servers/jdocs"
	tokenserver "github.com/kercre123/wire-pod/chipper/pkg/servers/token"
	"github.com/kercre123/wire-pod/chipper/pkg/vars"
	wpweb "github.com/kercre123/wire-pod/chipper/pkg/wirepod/config-ws"
	wp "github.com/kercre123/wire-pod/chipper/pkg/wirepod/preqs"
	"github.com/kercre123/wire-pod/chipper/pkg/wirepod/robotsession"
	sdkWeb "github.com/kercre123/wire-pod/chipper/pkg/wirepod/sdkapp"
	ttr "github.com/kercre123/wire-pod/chipper/pkg/wirepod/ttr"
	"github.com/soheilhy/cmux"

	//	grpclog "github.com/digital-dream-labs/hugh/grpc/interceptors/logger"

	grpcserver "github.com/digital-dream-labs/hugh/grpc/server"
)

var PostingmDNS bool

var serverOne cmux.CMux
var serverTwo cmux.CMux
var listenerOne net.Listener
var listenerTwo net.Listener
var voiceProcessor *wp.Server

// grpcServer *grpc.Servervar
var chipperServing bool = false

func serveOk(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintf(w, "ok")
}

func httpServe(l net.Listener) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/ok:80", serveOk)
	mux.HandleFunc("/ok", serveOk)
	s := &http.Server{
		Handler: mux,
	}
	return s.Serve(l)
}

func grpcServe(l net.Listener, p *wp.Server) error {
	srv, err := grpcserver.New(
		grpcserver.WithViper(),
		grpcserver.WithReflectionService(),
		grpcserver.WithInsecureSkipVerify(),
	)
	if err != nil {
		log.Fatal(err)
	}

	s, _ := chipperserver.New(
		chipperserver.WithIntentProcessor(p),
		chipperserver.WithKnowledgeGraphProcessor(p),
		chipperserver.WithIntentGraphProcessor(p),
	)

	tokenServer := tokenserver.NewTokenServer()
	jdocsServer := jdocsserver.NewJdocsServer()
	//jdocsserver.IniToJson()

	chipperpb.RegisterChipperGrpcServer(srv.Transport(), s)
	jdocspb.RegisterJdocsServer(srv.Transport(), jdocsServer)
	tokenpb.RegisterTokenServer(srv.Transport(), tokenServer)

	return srv.Transport().Serve(l)
}

// ensureRobotSessionRegistry makes robotsession.Default available early
// (after BotInfo load via vars.Init). Does not overwrite an existing registry
// (e.g. lazy-created by RobotGetter before this runs).
func ensureRobotSessionRegistry() {
	if robotsession.Default == nil {
		robotsession.Default = robotsession.NewRegistry()
		logger.Println("robotsession: Default registry created at chipper start")
	}
}

// dropAllRobotSessions closes every shared Vector session (clean exit / SIGTERM).
func dropAllRobotSessions() {
	if robotsession.Default != nil {
		logger.Println("robotsession: DropAll")
		robotsession.Default.DropAll()
	}
}

// warmRobotStateStreams optionally dials each enrolled robot and starts the
// long robot_state stream early so sensor/ambient/voice share a ready session.
// Safe when BotInfo is empty; StartStateStream is idempotent.
func warmRobotStateStreams() {
	for _, bot := range vars.BotInfo.Robots {
		esn := bot.Esn
		go func(esn string) {
			if robotsession.Default == nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			sess, err := robotsession.Default.Get(ctx, esn)
			if err != nil {
				logger.Println("robotsession: warm Get " + esn + ": " + err.Error())
				return
			}
			if err := sess.StartStateStream(context.Background()); err != nil {
				logger.Println("robotsession: warm StartStateStream " + esn + ": " + err.Error())
			}
		}(esn)
	}
}

// watchShutdownSignals closes robot sessions on SIGTERM/SIGINT so gRPC
// channels are torn down cleanly before process exit (supervisor bounce).
func watchShutdownSignals() {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		logger.Println("Received " + sig.String() + "; closing robot sessions")
		dropAllRobotSessions()
		StopServer()
	}()
}

func BeginWirepodSpecific(sttInitFunc func() error, sttHandlerFunc interface{}, voiceProcessorName string) error {
	logger.Init()

	// begin wirepod stuff
	vars.Init()
	// Robot session registry: early, before bot loops / SDK web / voice paths.
	// Must not replace an existing Default (lazy RobotGetter may have created it).
	ensureRobotSessionRegistry()
	var err error
	voiceProcessor, err = wp.New(sttInitFunc, sttHandlerFunc, voiceProcessorName)
	wpweb.SttInitFunc = sttInitFunc
	go sdkWeb.BeginServer()
	http.HandleFunc("/api-chipper/", ChipperHTTPApi)
	if err != nil {
		return err
	}
	return nil
}

func StartFromProgramInit(sttInitFunc func() error, sttHandlerFunc interface{}, voiceProcessorName string) {
	if runtime.GOOS == "android" || runtime.GOOS == "ios" {
		os.Setenv("DEBUG_LOGGING", "true")
		os.Setenv("STT_SERVICE", "vosk")
	}
	watchShutdownSignals()
	err := BeginWirepodSpecific(sttInitFunc, sttHandlerFunc, voiceProcessorName)
	if err != nil {
		logger.Println("\033[33m\033[1mWire-pod is not setup. Use the webserver at port 8080 to set up wire-pod.\033[0m")
	} else if !vars.APIConfig.PastInitialSetup {
		logger.Println("\033[33m\033[1mWire-pod is not setup. Use the webserver at port 8080 to set up wire-pod.\033[0m")
	} else if (vars.APIConfig.STT.Service == "vosk" || vars.APIConfig.STT.Service == "whisper.cpp") && vars.APIConfig.STT.Language == "" {
		logger.Println("\033[33m\033[1mLanguage value is blank, but STT service is " + vars.APIConfig.STT.Service + ". Reinitiating setup process.\033[0m")
		logger.Println("\033[33m\033[1mWire-pod is not setup. Use the webserver at port 8080 to set up wire-pod.\033[0m")
		vars.APIConfig.PastInitialSetup = false
	} else {
		go StartChipper()
	}
	// main thread is configuration ws
	wpweb.StartWebServer()
}

func RestartServer() {
	if chipperServing {
		serverOne.Close()
		serverTwo.Close()
		listenerOne.Close()
		listenerTwo.Close()
	}
	go StartChipper()
}

func StopServer() {
	dropAllRobotSessions()
	if chipperServing {
		serverOne.Close()
		serverTwo.Close()
		listenerOne.Close()
		listenerTwo.Close()
	}
}

func StartChipper() {
	// load certs
	if vars.APIConfig.Server.EPConfig && runtime.GOOS != "android" {
		go mdnshandler.PostmDNS()
	}
	var certPub []byte
	var certPriv []byte
	if runtime.GOOS == "android" || runtime.GOOS == "ios" {
		if vars.APIConfig.Server.EPConfig {
			certPub, _ = os.ReadFile(vars.AndroidPath + "/static/epod/ep.crt")
			certPriv, _ = os.ReadFile(vars.AndroidPath + "/static/epod/ep.key")
		} else {
			var err error
			certPub, _ = os.ReadFile(vars.AndroidPath + "/wire-pod/certs/cert.crt")
			certPriv, err = os.ReadFile(vars.AndroidPath + "/wire-pod/certs/cert.key")
			if err != nil {
				logger.Println("wire-pod is not setup.")
				return
			}
		}
	} else {
		if vars.APIConfig.Server.EPConfig {
			certPub, _ = os.ReadFile("./epod/ep.crt")
			certPriv, _ = os.ReadFile("./epod/ep.key")
		} else {
			var err error
			certPub, _ = os.ReadFile("../certs/cert.crt")
			certPriv, err = os.ReadFile("../certs/cert.key")
			if err != nil {
				logger.Println("wire-pod is not setup.")
				return
			}
		}
	}

	logger.Println("Initiating TLS listener, cmux, gRPC handler, and REST handler")
	cert, err := tls.X509KeyPair(certPub, certPriv)
	if err != nil {
		logger.Println(err)
		os.Exit(1)
	}
	if runtime.GOOS == "android" && vars.APIConfig.Server.Port == "443" {
		logger.Println("not starting chipper at port 443 because android")
	} else {
		logger.Println("Starting chipper server at port " + vars.APIConfig.Server.Port)
		listenerOne, err = tls.Listen("tcp", ":"+vars.APIConfig.Server.Port, &tls.Config{
			Certificates: []tls.Certificate{cert},
			CipherSuites: nil,
		})
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
	}
	serverOne = cmux.New(listenerOne)
	grpcListenerOne := serverOne.Match(cmux.HTTP2())
	httpListenerOne := serverOne.Match(cmux.HTTP1Fast())
	go grpcServe(grpcListenerOne, voiceProcessor)
	go httpServe(httpListenerOne)

	if vars.APIConfig.Server.EPConfig && os.Getenv("NO8084") != "true" {
		logger.Println("Starting chipper server at port 8084 for 2.0.1 compatibility")
		listenerTwo, err = tls.Listen("tcp", ":8084", &tls.Config{
			Certificates: []tls.Certificate{cert},
			CipherSuites: nil,
		})
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		serverTwo = cmux.New(listenerTwo)
		grpcListenerTwo := serverTwo.Match(cmux.HTTP2())
		httpListenerTwo := serverTwo.Match(cmux.HTTP1Fast())
		go grpcServe(grpcListenerTwo, voiceProcessor)
		go httpServe(httpListenerTwo)
	}

	fmt.Println("\033[33m\033[1mwire-pod started successfully!\033[0m")

	// Ensure registry exists even if StartChipper was invoked without
	// BeginWirepodSpecific (e.g. RestartServer after partial setup).
	ensureRobotSessionRegistry()
	// Optional warm-start: dial + StartStateStream per BotInfo robot.
	// Sensor/ambient/behavior-tick also start streams; StartStateStream is idempotent.
	go warmRobotStateStreams()

	go ttr.StartAmbientLoop()
	go ttr.StartBehaviorTickLoop()

	go ttr.StartSensorReactionsForAllBots()

	chipperServing = true
	if vars.APIConfig.Server.EPConfig && os.Getenv("NO8084") != "true" {
		if runtime.GOOS != "android" {
			go serverOne.Serve()
		}
		serverTwo.Serve()
		logger.Println("Stopping chipper server")
		chipperServing = false
		dropAllRobotSessions()
	} else {
		serverOne.Serve()
		logger.Println("Stopping chipper server")
		chipperServing = false
		dropAllRobotSessions()
	}
}
