use std::collections::HashMap;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use anyhow::{Result, anyhow};
use tokio_util::sync::CancellationToken;

#[derive(Debug, Clone)]
pub struct ScheduledTaskInfo {
    pub id: String,
    pub task: String,
    pub interval: Duration,
    pub repeat: bool,
    pub key: String,
    pub conversation_id: String,
    pub chat_id: Option<i64>,
}

#[derive(Clone)]
pub struct TaskFired {
    pub id: String,
    pub task: String,
    pub key: String,
    pub conversation_id: String,
    pub chat_id: Option<i64>,
}

struct LiveTask {
    info: ScheduledTaskInfo,
    cancel: CancellationToken,
}

#[derive(Clone, Default)]
pub struct TaskScheduler {
    inner: Arc<Mutex<SchedulerInner>>,
}

#[derive(Default)]
struct SchedulerInner {
    tasks: HashMap<String, LiveTask>,
    counter: usize,
}

impl TaskScheduler {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn add<F>(
        &self,
        key: impl Into<String>,
        conversation_id: impl Into<String>,
        chat_id: Option<i64>,
        task: impl Into<String>,
        interval: Duration,
        repeat: bool,
        on_fire: F,
    ) -> String
    where
        F: Fn(TaskFired) + Send + Sync + 'static,
    {
        let mut inner = self.inner.lock().unwrap();
        inner.counter += 1;
        let id = format!("task_{}", inner.counter);
        let info = ScheduledTaskInfo {
            id: id.clone(),
            task: task.into(),
            interval,
            repeat,
            key: key.into(),
            conversation_id: conversation_id.into(),
            chat_id,
        };
        let cancel = CancellationToken::new();
        inner.tasks.insert(
            id.clone(),
            LiveTask {
                info: info.clone(),
                cancel: cancel.clone(),
            },
        );
        drop(inner);

        let scheduler = self.clone();
        let on_fire = Arc::new(on_fire);
        tokio::spawn(async move {
            loop {
                tokio::select! {
                    _ = cancel.cancelled() => break,
                    _ = tokio::time::sleep(interval) => {
                        if cancel.is_cancelled() {
                            break;
                        }
                        on_fire(TaskFired {
                            id: info.id.clone(),
                            task: info.task.clone(),
                            key: info.key.clone(),
                            conversation_id: info.conversation_id.clone(),
                            chat_id: info.chat_id,
                        });
                        if !info.repeat {
                            let mut inner = scheduler.inner.lock().unwrap();
                            inner.tasks.remove(&info.id);
                            break;
                        }
                    }
                }
            }
        });

        id
    }

    pub fn cancel(&self, id: &str) -> Result<()> {
        let mut inner = self.inner.lock().unwrap();
        let task = inner
            .tasks
            .remove(id)
            .ok_or_else(|| anyhow!("task {id} not found"))?;
        task.cancel.cancel();
        Ok(())
    }

    pub fn list(&self, key: Option<&str>) -> Vec<ScheduledTaskInfo> {
        let inner = self.inner.lock().unwrap();
        let mut out: Vec<ScheduledTaskInfo> = inner
            .tasks
            .values()
            .filter(|t| key.map(|k| t.info.key == k).unwrap_or(true))
            .map(|t| t.info.clone())
            .collect();
        out.sort_by(|a, b| task_number(&a.id).cmp(&task_number(&b.id)));
        out
    }

    pub fn len(&self) -> usize {
        self.inner.lock().unwrap().tasks.len()
    }
}

fn task_number(id: &str) -> usize {
    id.strip_prefix("task_")
        .and_then(|n| n.parse::<usize>().ok())
        .unwrap_or(0)
}

pub fn parse_interval(input: &str) -> Result<Duration> {
    let s = input.trim().to_lowercase();
    match s.as_str() {
        "daily" => return Ok(Duration::from_secs(24 * 60 * 60)),
        "hourly" => return Ok(Duration::from_secs(60 * 60)),
        "weekly" => return Ok(Duration::from_secs(7 * 24 * 60 * 60)),
        "minutely" => return Ok(Duration::from_secs(60)),
        "" => return Err(anyhow!("empty interval")),
        _ => {}
    }

    let bytes = s.as_bytes();
    let mut i = 0;
    let mut total_secs = 0.0_f64;
    let mut parsed_any = false;
    while i < bytes.len() {
        while i < bytes.len() && bytes[i].is_ascii_whitespace() {
            i += 1;
        }
        if i >= bytes.len() {
            break;
        }
        let num_start = i;
        while i < bytes.len() && (bytes[i].is_ascii_digit() || bytes[i] == b'.') {
            i += 1;
        }
        if num_start == i {
            return Err(anyhow!("invalid duration: {input}"));
        }
        let number: f64 = s[num_start..i]
            .parse()
            .map_err(|_| anyhow!("invalid duration: {input}"))?;
        let unit_start = i;
        while i < bytes.len() && bytes[i].is_ascii_alphabetic() {
            i += 1;
        }
        let unit = &s[unit_start..i];
        let multiplier = match unit {
            "ns" => 1e-9,
            "us" | "µs" => 1e-6,
            "ms" => 1e-3,
            "s" => 1.0,
            "m" => 60.0,
            "h" => 3600.0,
            "d" => 86400.0,
            _ => return Err(anyhow!("unknown unit '{unit}' in duration: {input}")),
        };
        total_secs += number * multiplier;
        parsed_any = true;
    }
    if !parsed_any || total_secs <= 0.0 {
        return Err(anyhow!("invalid duration: {input}"));
    }
    Ok(Duration::from_secs_f64(total_secs))
}

pub fn format_task_list(tasks: &[ScheduledTaskInfo]) -> String {
    if tasks.is_empty() {
        return "No scheduled tasks.".to_string();
    }
    let mut out = String::new();
    for t in tasks {
        let repeat = if t.repeat { "repeating" } else { "one-shot" };
        out.push_str(&format!(
            "- [{}] {} (every {}, {})\n",
            t.id,
            t.task,
            format_duration(t.interval),
            repeat
        ));
    }
    out
}

pub fn format_duration(d: Duration) -> String {
    let secs = d.as_secs();
    if secs % 86400 == 0 && secs >= 86400 {
        format!("{}d", secs / 86400)
    } else if secs % 3600 == 0 && secs >= 3600 {
        format!("{}h", secs / 3600)
    } else if secs % 60 == 0 && secs >= 60 {
        format!("{}m", secs / 60)
    } else {
        format!("{}s", secs)
    }
}
