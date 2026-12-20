package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"immortal/tui"
	"immortal/utils"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"
)

var (
	flagBaseURL = flag.String("base-url", "https://openrouter.ai/api/v1", "LLM API base URL")
	flagModel   = flag.String("model", "deepseek-v4-flash", "LLM model name")
	flagClear   = flag.Bool("clear", false, "clear all conversation history")
	flagTUI     = flag.Bool("tui", false, "force TUI mode")
	flagNoTUI   = flag.Bool("no-tui", false, "disable TUI mode (headless)")
	flagNoTG    = flag.Bool("no-tg", false, "disable Telegram bot")
	flagWeb     = flag.Bool("web", false, "enable WebSocket web server")
	testFlag    = flag.Bool("test", false, "run in test mode (no TUI, no Telegram)")
)

var responses int = 0

func GetTasksFromFile() []string {
	data, err := os.ReadFile("messages.txt")
	if err != nil {
		return []string{}
	}
	return strings.Split(string(data), "\n")
}

func PushToChannelA(ctx context.Context, events chan<- utils.Event, wg *sync.WaitGroup) {
	defer wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		default:
			tasks := GetTasksFromFile()
			if len(tasks) > 0 {
				os.WriteFile("messages.txt", []byte(""), 0644)
				for _, task := range tasks {
					if strings.TrimSpace(task) == "" {
						continue
					}
					select {
					case events <- utils.Event{Type: utils.EventTypeUserMessage, Payload: task}:
					case <-ctx.Done():
						return
					}
				}
			}
			time.Sleep(5 * time.Second)
		}
	}
}

func runAgent(wg *sync.WaitGroup, ctx context.Context, events <-chan utils.Event, db *sql.DB, responseCh chan<- string) {
	defer wg.Done()

	f, err := os.OpenFile("responses.txt", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		utils.DebugPrint("Error opening responses file: %v\n", err)
		return
	}
	defer f.Close()

	// signalCompletion sends response to clear TUI thinking indicator.
	// Must be non-blocking so recovery on a cancelled context doesn't hang.
	signalCompletion := func(r string) {
		if responseCh == nil {
			return
		}
		select {
		case responseCh <- r:
		case <-ctx.Done():
		}
	}

	store := utils.NewChannelConversationStore(db, "default")

	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			select {
			case <-ctx.Done():
				return
			default:
			}

			content, ok := event.Payload.(string)
			if !ok {
				continue
			}
			utils.DebugPrint("[agent] received user message: %s\n", content)

			// Scheduled task firings (⏰ prefix) are ephemeral and not persisted.
			isScheduled := strings.HasPrefix(content, "⏰ ")

			// Legacy/background task cancellation: AbortCh cancels taskCtx for
			// callers that still use this event path (TUI chat runs use the
			// shared conversation manager instead).
			taskCtx, taskCancel := context.WithCancel(ctx)
			done := make(chan struct{})
			aborted := make(chan struct{})
			go func() {
				select {
				case <-utils.AbortCh:
					close(aborted)
					taskCancel()
				case <-done:
				}
			}()

			result := utils.RunTurn(taskCtx, utils.TurnRequest{
				ConversationID: "default",
				Prompt:         content,
				Ephemeral:      isScheduled,
				Store:          store,
				Observer:       utils.HookObserver(),
			})

			close(done)
			taskCancel()
			select {
			case <-aborted:
			default:
			}

			response := result.Response
			if response != "" {
				responses++
				currentCount := responses
				timestamp := time.Now().Format("2006-01-02 15:04:05")
				logEntry := fmt.Sprintf("[%s]\nUser: %s\nAssistant: %s\n%s\n",
					timestamp, content, response, strings.Repeat("-", 40))

				if _, err := f.WriteString(logEntry); err != nil {
					utils.DebugPrint("Error writing to file: %v\n", err)
				}

				if utils.PrintHook == nil {
					utils.DebugPrint("Processed task: %s (Total: %d)\n", content, currentCount)
				}
			}

			// Always signal completion to TUI so thinking indicator clears,
			// even on empty response (error/empty/cancel/panic cases).
			signalCompletion(response)
		}
	}
}

// debugLogWriter routes the standard logger through DebugPrint so log output
// never writes directly to the terminal while the TUI owns the screen.
type debugLogWriter struct{}

func (debugLogWriter) Write(p []byte) (int, error) {
	utils.DebugPrint("%s", string(p))
	return len(p), nil
}

func main() {
	flag.Parse()
	log.SetOutput(debugLogWriter{})
	start := time.Now()

	fmt.Println("Initializing database...")
	db := utils.InitDB()
	utils.DB = db
	defer db.Close()
	fmt.Println("Database initialized.")

	if *flagClear {
		fmt.Println("Clearing all conversation history...")
		utils.ClearConversations(db)
		_ = utils.ClearWebConversations(db)
		fmt.Println("Done.")
		return
	}

	fmt.Printf("Initializing OpenAI client [model=%s, base-url=%s]...\n", *flagModel, *flagBaseURL)
	err := utils.InitOpenAIClient(*flagBaseURL, *flagModel)
	if err != nil {
		fmt.Printf("Error initializing OpenAI client: %v\n", err)
		return
	}
	fmt.Println("OpenAI client initialized successfully.")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigs
		utils.DebugPrint("\nShutting down...\n")
		cancel()
		select {
		case <-sigs:
			utils.DebugPrint("Force exiting...\n")
			os.Exit(1)
		case <-time.After(1 * time.Second):
			utils.DebugPrint("Shutdown timeout, force exiting...\n")
			os.Exit(1)
		}
	}()

	// changes here for full blown audio based agent
	if *testFlag {
		fmt.Println("Test mode enabled. No TUI, no Telegram.")
		return
	}

	var wg sync.WaitGroup
	wg.Add(2)
	eventsChannels := make(chan utils.Event, 100)
	responseCh := make(chan string, 100)
	utils.AbortCh = make(chan struct{})
	utils.InitLocalScheduler(eventsChannels)

	// One shared conversation runtime serves both the TUI and the web UI.
	manager := utils.NewWebManager(db)
	go func() {
		<-ctx.Done()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer shutdownCancel()
		manager.Shutdown(shutdownCtx)
	}()

	go PushToChannelA(ctx, eventsChannels, &wg)

	go runAgent(&wg, ctx, eventsChannels, db, responseCh)

	// Auto-start Telegram bot if TELEGRAM_BOT_TOKEN is set and not disabled
	if os.Getenv("TELEGRAM_BOT_TOKEN") != "" && !*flagNoTG {
		wg.Go(func() {
			utils.StartTelegramBot(ctx, db)
		})
		fmt.Println("Telegram bot goroutine started.")
	}

	// Start WebSocket server if --web flag is set
	if *flagWeb {
		webServer := utils.NewWebServerWithManager(eventsChannels, db, manager)
		webServer.Model = *flagModel
		wg.Go(func() {
			webServer.Start(ctx)
		})
		fmt.Println("WebSocket server started.")
	}

	// Start TUI if appropriate
	useTUI := false
	if *flagTUI {
		useTUI = true
	} else if !*flagNoTUI && term.IsTerminal(int(os.Stdin.Fd())) {
		useTUI = true
	}

	if useTUI {
		fmt.Println("TUI started.")
		wg.Go(func() {
			tui.RunTUI(ctx, cancel, db, manager, eventsChannels, responseCh, flagModel)
		})
	}

	wg.Wait()
	finalShutdownCtx, finalShutdownCancel := context.WithTimeout(context.Background(), 3*time.Second)
	manager.Shutdown(finalShutdownCtx)
	finalShutdownCancel()
	end := time.Since(start)
	fmt.Printf("Total time: %v\n", end)
	fmt.Println("Total Responses:", responses)
	fmt.Println("All systems shut down successfully.")
}
