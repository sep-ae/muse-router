// Muse Router v5.0 (Satpam Area 51) — Hybrid Gemini & SQLite multi-agent Discord coordinator.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/bwmarrin/discordgo"

	"muse-router/internal/api"
	"muse-router/internal/config"
	"muse-router/internal/discord"
	"muse-router/internal/router"
	"muse-router/internal/store"
)

func main() {
	envPath := flag.String("env", ".env", "Path ke file .env lokal (opsional)")
	dryRun := flag.Bool("dry-run", false, "Jalankan mode simulasi lokal tanpa membuka koneksi Discord")
	flag.Parse()

	if err := config.LoadDotEnv(*envPath); err != nil {
		log.Fatalf("gagal baca %s: %v", *envPath, err)
	}

	cfg, err := config.Load(*dryRun)
	if err != nil {
		log.Fatalf("konfigurasi tidak valid: %v", err)
	}

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		log.Fatalf("database gagal dibuka: %v", err)
	}
	defer st.Close()

	rt := router.New(cfg)

	var messenger discord.Messenger
	var dryMessenger *api.DryRunMessenger
	var dgSession *discordgo.Session

	if cfg.DryRun {
		dryMessenger = &api.DryRunMessenger{BotID: "0000000000"}
		messenger = dryMessenger
		log.Printf("MODE DRY-RUN AKTIF (tanpa koneksi Discord) — gunakan POST http://%s/simulate untuk uji lokal", cfg.HTTPAddr)
	} else {
		dgSession, err = discordgo.New("Bot " + cfg.SatpamToken)
		if err != nil {
			log.Fatalf("sesi Discord gagal dibuat: %v", err)
		}
		dgSession.Identify.Intents = discordgo.IntentsGuilds |
			discordgo.IntentsGuildMessages |
			discordgo.IntentsMessageContent
		messenger = &discord.SessionMessenger{Session: dgSession}
	}

	coord := discord.NewCoordinator(cfg, st, rt, messenger)

	if dgSession != nil {
		dgSession.AddHandler(coord.OnDiscordMessage)
		if err := dgSession.Open(); err != nil {
			log.Fatalf("muse-router gagal online di Discord: %v", err)
		}
		defer dgSession.Close()
		log.Printf("muse-router online sebagai @%s di %s (agent: %s | reviewer: %s)",
			dgSession.State.User.Username,
			cfg.ServerName,
			strings.Join(cfg.SortedAgents(), ", "),
			cfg.Reviewer)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go coord.RunReminderLoop(ctx)

	apiSrv := api.NewServer(cfg, st, coord, messenger, dryMessenger)
	httpSrv := apiSrv.NewHTTPServer()

	go func() {
		llmInfo := "fallback rule-based"
		if cfg.GeminiAPIKey != "" {
			llmInfo = "Gemini " + cfg.GeminiModel
		}
		log.Printf("API trigger & workload aktif di http://%s (router: %s)", cfg.HTTPAddr, llmInfo)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("HTTP server berhenti: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	log.Println("Menerima sinyal berhenti, menutup koneksi dengan rapi...")
	cancel()

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer shutCancel()
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		log.Printf("peringatan shutdown HTTP: %v", err)
	}
	log.Println("Muse Router berhenti dengan aman.")
}
