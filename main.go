// Muse Router — Hybrid Gemini & SQLite multi-agent Discord coordinator.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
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
	dryRun := flag.Bool("dry-run", false, "Jalankan mode simulasi HTTP lokal tanpa koneksi Discord")
	chatMode := flag.Bool("chat", false, "Mode terminal interaktif untuk menguji parsing Gemini & alur tugas lokal")
	flag.Parse()

	if *chatMode {
		*dryRun = true
	}

	if err := config.LoadDotEnv(*envPath); err != nil {
		log.Fatalf("gagal baca %s: %v", *envPath, err)
	}

	cfg, err := config.Load(*dryRun)
	if err != nil {
		log.Fatalf("konfigurasi tidak valid: %v", err)
	}

	st, err := store.Open(cfg.DataDir, cfg.HeartbeatTimeout)
	if err != nil {
		log.Fatalf("database gagal dibuka: %v", err)
	}
	defer st.Close()

	rt := router.New(cfg)

	if *chatMode {
		runInteractiveChat(cfg, st, rt)
		return
	}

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

// runInteractiveChat runs a terminal REPL so the user can test Gemini intent/task parsing & coordinator flows live.
func runInteractiveChat(cfg config.Config, st *store.Store, rt *router.Router) {
	dry := &api.DryRunMessenger{BotID: "0000000000"}
	coord := discord.NewCoordinator(cfg, st, rt, dry)

	fmt.Println("===================================================================")
	fmt.Printf(" 🧪 MUSE ROUTER v5.0 — MODE TES CHAT & PARSING (%s)\n", cfg.ServerName)
	fmt.Println("===================================================================")
	fmt.Printf(" Agent Terdaftar : %s (Reviewer: %s)\n", strings.Join(cfg.SortedAgents(), ", "), cfg.Reviewer)
	fmt.Printf(" Database SQLite : %s/muse-router.db\n", cfg.DataDir)
	if cfg.GeminiAPIKey != "" {
		fmt.Printf(" Otak LLM Router : ✅ GEMINI AKTIF (model: %s)\n", cfg.GeminiModel)
	} else {
		fmt.Println(" Otak LLM Router : ⚠️ GEMINI_API_KEY belum diisi di .env (jalan mode fallback rule-based)")
	}
	fmt.Println("-------------------------------------------------------------------")
	fmt.Println(" Cara pakai:")
	fmt.Println("  • Ketik kalimat bebas seolah chat di Discord (mis: 'tolong cek harga btc hari ini')")
	fmt.Println("  • Tes multi-agent: 'claude audit kontrak ini, budi cari berita ihsg'")
	fmt.Println("  • Tes perintah: '!help', '!summary', '!workload', '!status', '!detail <id>', '!jadwal tambah 07:00 ringkas btc', '!stop'")
	fmt.Println("  • Simulasi chat dari bot agent: 'as:worker1 USUL @worker2 tarik data Q3'")
	fmt.Println("  • Ketik 'exit' atau 'keluar' untuk selesai.")
	fmt.Println("===================================================================")

	sc := bufio.NewScanner(os.Stdin)
	msgSeq := 1
	for {
		fmt.Print("\nBos > ")
		if !sc.Scan() {
			break
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.EqualFold(line, "exit") || strings.EqualFold(line, "keluar") || strings.EqualFold(line, "quit") {
			fmt.Println("Selesai uji coba. Sampai jumpa broh!")
			return
		}

		authorID := cfg.OwnerID
		if authorID == "" {
			authorID = "777777777"
		}
		isBot := false
		content := line

		// Support "as:budi <message>" to simulate agent messages in terminal!
		if strings.HasPrefix(strings.ToLower(line), "as:") {
			parts := strings.SplitN(line, " ", 2)
			if len(parts) == 2 {
				who := strings.TrimPrefix(parts[0], "as:")
				who = strings.TrimPrefix(who, "AS:")
				if ag, ok := cfg.ResolveAgent(who); ok {
					authorID = cfg.AgentIDs[ag]
					isBot = true
					content = strings.TrimSpace(parts[1])
				}
			}
		}

		// Show raw Router/Gemini parsing preview for non-command owner messages!
		if !isBot && (!strings.HasPrefix(content, "!") || strings.HasPrefix(strings.ToLower(content), "!tugas")) {
			wls, _ := st.GetWorkloads(cfg.SortedAgents(), cfg.Reviewer, cfg.MaxLoadPerAgent)
			dec := rt.RouteOwnerMessage(context.Background(), content, dry.BotUserID(), wls, strings.HasPrefix(strings.ToLower(content), "!tugas"))
			decJSON, _ := json.MarshalIndent(dec, "   ", "  ")
			fmt.Printf("\n🧠 [Hasil Parsing Router/Gemini]:\n   %s\n", string(decJSON))
		}

		_ = dry.Drain()
		coord.HandleIncoming(context.Background(), discord.IncomingMessage{
			ID:          fmt.Sprintf("chat-%d", msgSeq),
			GuildID:     "local-guild",
			ChannelID:   "general-local",
			AuthorID:    authorID,
			AuthorIsBot: isBot,
			Content:     content,
		})
		msgSeq++

		replies := dry.Drain()
		if len(replies) == 0 {
			fmt.Println("\n🤖 [Satpam]: (diam / diabaikan sesuai aturan anti-loop — bukan perintah kerja)")
			continue
		}
		for _, rep := range replies {
			pretty := prettifyMentions(rep.Content, cfg)
			fmt.Printf("\n🤖 [Satpam -> #%s]:\n%s\n", rep.ChannelID, pretty)
		}
	}
	if err := sc.Err(); err != nil {
		log.Printf("chat scanner error: %v", err)
	}
}

func prettifyMentions(s string, cfg config.Config) string {
	out := s
	for name, id := range cfg.AgentIDs {
		out = strings.ReplaceAll(out, "<@"+id+">", "@"+name)
	}
	if cfg.OwnerID != "" {
		out = strings.ReplaceAll(out, "<@"+cfg.OwnerID+">", "@Owner")
	}
	if cfg.RoomChan != "" {
		out = strings.ReplaceAll(out, "<#"+cfg.RoomChan+">", "#room-agent")
	}
	if cfg.ReviewChan != "" {
		out = strings.ReplaceAll(out, "<#"+cfg.ReviewChan+">", "#review")
	}
	return out
}
