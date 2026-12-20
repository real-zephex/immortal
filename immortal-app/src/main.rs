#![cfg_attr(all(windows, not(debug_assertions)), windows_subsystem = "windows")]
#![allow(dead_code)]

mod db;
mod markdown;
mod models;
mod runtime;
mod scheduler;
mod telegram;
#[cfg(test)]
mod tests;
mod theme;
mod tools;
mod ui;

fn print_help() {
    println!(
        "Immortal Agent — native desktop autonomous agent\n\n\
         USAGE:\n  immortal-app [OPTIONS]\n\n\
         OPTIONS:\n  \
         --base-url <URL>   LLM API base URL (default: https://openrouter.ai/api/v1)\n  \
         --model <MODEL>    LLM model name (default: deepseek-v4-flash)\n  \
         --no-tg            disable the Telegram bot even if TELEGRAM_BOT_TOKEN is set\n  \
         --clear            clear all conversation history and exit\n  \
         -h, --help         show this help\n\n\
         ENVIRONMENT:\n  \
         IMMORTAL_API_KEY     API key for the OpenAI-compatible LLM endpoint\n  \
         JINA_API_KEY         API key for web_search / url_fetch tools\n  \
         TELEGRAM_BOT_TOKEN   optional Telegram bot token\n  \
         GROQ_API_KEY         optional Groq key for Telegram voice transcription\n  \
         AGENT_MAIL_API_KEY   optional AgentMail key for the mail tool\n  \
         INBOX_NAME           optional AgentMail inbox name"
    );
}

fn main() {
    let mut base_url = "https://openrouter.ai/api/v1".to_string();
    let mut model = "deepseek-v4-flash".to_string();
    let mut no_telegram = false;
    let mut clear = false;

    let args: Vec<String> = std::env::args().skip(1).collect();
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--base-url" => {
                if let Some(value) = args.get(i + 1) {
                    base_url = value.clone();
                    i += 1;
                } else {
                    eprintln!("--base-url requires a value");
                    std::process::exit(2);
                }
            }
            "--model" => {
                if let Some(value) = args.get(i + 1) {
                    model = value.clone();
                    i += 1;
                } else {
                    eprintln!("--model requires a value");
                    std::process::exit(2);
                }
            }
            "--no-tg" => no_telegram = true,
            "--clear" => clear = true,
            "-h" | "--help" => {
                print_help();
                return;
            }
            other => {
                eprintln!("unknown argument: {other} (use --help)");
                std::process::exit(2);
            }
        }
        i += 1;
    }

    let db = match db::Db::open_default() {
        Ok(db) => db,
        Err(err) => {
            eprintln!("failed to open ~/.immortal-agent.db: {err:#}");
            std::process::exit(1);
        }
    };

    if clear {
        if let Err(err) = db
            .clear_all_web_conversations()
            .and_then(|_| db.clear_all_channel_conversations())
        {
            eprintln!("failed to clear conversations: {err:#}");
            std::process::exit(1);
        }
        println!("Cleared all conversation history.");
        return;
    }

    if db
        .list_web_conversations()
        .map(|convs| convs.is_empty())
        .unwrap_or(false)
    {
        let _ = db.create_web_conversation("New chat");
    }

    let tokio_rt = match tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
    {
        Ok(rt) => rt,
        Err(err) => {
            eprintln!("failed to start tokio runtime: {err}");
            std::process::exit(1);
        }
    };

    let (event_tx, event_rx) = async_channel::unbounded();
    let config = runtime::Config {
        base_url,
        model,
        api_key: std::env::var("IMMORTAL_API_KEY").unwrap_or_default(),
    };
    let runtime = runtime::AgentRuntime::new(db, config, event_tx, tokio_rt.handle().clone());

    if !no_telegram {
        tokio_rt.block_on(async {
            telegram::start_telegram_bot(runtime.clone());
        });
    }

    ui::run(runtime, event_rx);

    tokio_rt.shutdown_timeout(std::time::Duration::from_millis(500));
}
