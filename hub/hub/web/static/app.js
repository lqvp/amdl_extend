/* amd-hub's client, in one file.
 *
 * No HTMX. The brief named server-rendered HTMX templates, and the server-rendered half is
 * what is here -- every page arrives complete from Jinja2 and every action is a form that
 * works without this file. What is missing is the HTMX *runtime*: htmx's live-update
 * extensions would otherwise provide the queue connection, and a ~3 KB script fetched from
 * a CDN at page load is a worse trade for a tool on a home LAN than native WebSocket support.
 * The queue socket
 * reconnects with backoff and receives a fresh snapshot after every reconnect. The templates
 * use `data-action` attributes rather than `hx-*` ones -- a `hx-post` on a page with no htmx
 * silently does nothing, which is the worst of both.
 *
 * (This line used to say "about a hundred lines", and said so for long enough that it had
 * become the file's least accurate statement. A header that understates the file is not
 * harmless: it is the number someone quotes when deciding whether to read it.)
 *
 * The two things this file must not get wrong:
 *
 *   - the snapshot. The stream sends every active job and a bounded recent terminal window,
 *     then one change at a time. A reconnect replaces that window and rehydrates history pages
 *     the user already opened; applying a snapshot as a merge would leave deleted rows visible.
 *   - the rows. `textContent` everywhere, never `innerHTML`. `skip_reason` holds directory
 *     names read off the filesystem, and a user-curated library really does contain
 *     directories called `<img src=x onerror=...>`. The server escapes them too; this is the
 *     second of the two, not the only.
 */
(function () {
  "use strict";

  /* The copy buttons live wherever a path is shown -- a skipped row's matched paths, a
   * library listing's album directories -- so this half runs before the queue guard below,
   * which returns early on pages that have no queue. Clipboard honesty: `navigator.clipboard`
   * only exists in a secure context, and the hub is served over plain HTTP on a LAN, so the
   * legacy path is not a fallback, it is the normal route. Both end in the same feedback:
   * the button says what happened, for a moment, and the text is never trusted into
   * `innerHTML` anywhere.
   */
  function copyFeedback(button, ok) {
    button.textContent = ok ? "copied" : "failed";
    window.setTimeout(function () {
      button.textContent = "copy";
    }, 1200);
  }

  function legacyCopy(text, done) {
    var area = document.createElement("textarea");
    area.value = text;
    area.setAttribute("readonly", "");
    area.style.position = "fixed";
    area.style.opacity = "0";
    document.body.appendChild(area);
    area.select();
    var ok = false;
    try {
      ok = document.execCommand("copy");
    } catch (err) {
      ok = false;
    }
    document.body.removeChild(area);
    done(ok);
  }

  function copyText(button) {
    var text = button.dataset.text || "";
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(
        function () { copyFeedback(button, true); },
        function () { legacyCopy(text, function (ok) { copyFeedback(button, ok); }); }
      );
    } else {
      legacyCopy(text, function (ok) { copyFeedback(button, ok); });
    }
  }

  document.addEventListener("click", function (event) {
    var target = event.target.closest('[data-action="copy-text"]');
    if (target) copyText(target);
  });

  /* `/` puts the cursor in the page's search box -- the queue's or the library's -- from
   * anywhere that is not already taking text. Both pages are lists a reader hunts through,
   * and reaching for the mouse to find a field on a page of a few thousand rows is the step
   * this saves. A box the page has not revealed yet (the queue's tools stay hidden until
   * this script has wired them) is left alone. */
  document.addEventListener("keydown", function (event) {
    if (event.key !== "/" || event.ctrlKey || event.metaKey || event.altKey) return;
    var target = event.target;
    var tag = target && target.tagName;
    if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || (target && target.isContentEditable)) {
      return;
    }
    var search = document.getElementById("queue-search") || document.getElementById("library-search");
    if (!search || search.offsetParent === null) return;
    event.preventDefault();
    search.focus();
    search.select();
  });

  initLibraryPage();

  function initLibraryPage() {
    var search = document.getElementById("library-search");
    var rows = document.getElementById("library-albums");
    if (!search || !rows) return;
    var count = document.getElementById("library-result-count");
    var timer = null;
    var request = 0;

    function text(tag, value, className) {
      var node = document.createElement(tag);
      if (className) node.className = className;
      node.textContent = value == null ? "" : String(value);
      return node;
    }

    function drawAlbums(albums, total) {
      rows.replaceChildren();
      albums.forEach(function (album) {
        var tr = document.createElement("tr");
        tr.appendChild(text("td", album.artist || "—"));
        tr.appendChild(text("td", album.name || "—"));
        tr.appendChild(text("td", album.tracks, "num"));
        var pathCell = text("td", "", "small");
        pathCell.appendChild(text("code", album.path));
        var copy = text("button", "copy");
        copy.type = "button";
        copy.dataset.action = "copy-text";
        copy.dataset.text = album.path;
        copy.title = "copy this path";
        pathCell.appendChild(copy);
        tr.appendChild(pathCell);
        rows.appendChild(tr);
      });
      if (!albums.length) {
        var empty = document.createElement("tr");
        empty.appendChild(text("td", "No matching album directories.", "muted"));
        empty.firstChild.colSpan = 4;
        rows.appendChild(empty);
      }
      if (count) count.textContent = albums.length + " of " + total + " album directories";
    }

    function runSearch() {
      var current = ++request;
      var url = "/api/library/albums?q=" + encodeURIComponent(search.value);
      fetch(url, { credentials: "same-origin" }).then(function (response) {
        if (!response.ok) throw new Error("Library search failed (" + response.status + ")");
        return response.json();
      }).then(function (data) {
        if (current === request) drawAlbums(data.albums, data.total_albums);
      }).catch(function (error) {
        if (current === request && count) count.textContent = error.message;
      });
    }

    search.addEventListener("input", function () {
      window.clearTimeout(timer);
      timer = window.setTimeout(runSearch, 160);
    });

    var duplicateButton = document.getElementById("library-duplicates-toggle");
    var report = document.getElementById("duplicate-report");
    if (duplicateButton && report) {
      duplicateButton.addEventListener("click", function () {
        report.hidden = false;
        duplicateButton.disabled = true;
        report.replaceChildren(text("p", "Scanning for possible name matches…", "muted"));
        fetch("/api/library/duplicates", { credentials: "same-origin" }).then(function (response) {
          if (!response.ok) throw new Error("Duplicate report failed (" + response.status + ")");
          return response.json();
        }).then(function (data) {
          report.replaceChildren();
          report.appendChild(text("p", data.warning, "warning"));
          report.appendChild(text("p", data.candidate_count + " possible match groups"));
          var list = document.createElement("ul");
          list.className = "duplicate-list";
          data.candidates.forEach(function (candidate) {
            var item = document.createElement("li");
            item.appendChild(text("strong", candidate.album_name + " — " + candidate.track_name));
            var paths = document.createElement("ul");
            candidate.directories.forEach(function (directory) {
              var path = document.createElement("li");
              path.appendChild(text("code", directory.path));
              var copy = text("button", "copy", "copy");
              copy.type = "button";
              copy.dataset.action = "copy-text";
              copy.dataset.text = directory.path;
              path.appendChild(copy);
              paths.appendChild(path);
            });
            item.appendChild(paths);
            list.appendChild(item);
          });
          if (!data.candidates.length) report.appendChild(text("p", "No candidate groups found.", "muted"));
          else report.appendChild(list);
        }).catch(function (error) {
          report.replaceChildren(text("p", error.message, "error"));
        }).finally(function () { duplicateButton.disabled = false; });
      });
    }
  }

  function healthBanner(body) {
    /* The three problems the page can see and the user cannot: the wrapper cannot
       serve downloads, a library root cannot be read, and a root that is mounted
       and empty (Docker autocreated the directory over a drive that is not there).
       Healthy input returns null -- the banner is never *present* when it is not
       needed, rather than present and empty. */
    var nodes = [];
    if (body && body.wrapper && body.wrapper.problem) {
      var w = body.wrapper;
      var headline;
      var detail;
      if (w.reason === "device-limit") {
        headline = "Apple's device limit has been reached.";
        detail = w.detail || "Remove an unused device in Apple Music, then press Start.";
      } else if (w.reason === "account-disabled") {
        headline = "Apple has disabled or locked this account.";
        detail = w.detail || "Resolve the account state at appleid.apple.com, then log in.";
      } else if (w.problem === "no-account") {
        headline = "No Apple account is logged in.";
        detail = "Log in on the queue page; the wrapper itself is ready.";
      } else {
        headline = "The wrapper is not serving.";
        detail = w.detail || "It is not answering.";
      }
      var p = el("p", "error");
      p.setAttribute("role", "alert");
      p.appendChild(el("strong", "health-headline", headline));
      p.appendChild(document.createTextNode(" " + detail + " "));
      var more = el("a", "health-more", "Details");
      more.href = "#wrapper-state";
      more.dataset.action = "open-wrapper-state";
      p.appendChild(more);
      nodes.push(p);
    }
    if (body && body.library) {
      if (body.library.scanning) {
        // The walk is minutes on a large library and the page no longer waits for it. Say
        // that instead of rendering "0 albums" as an empty root, and ask again until it lands.
        var scanning = el("p", "muted small", "Scanning the library\u2026");
        scanning.setAttribute("role", "status");
        nodes.push(scanning);
        scheduleStatusRefresh();
      } else {
      var roots = (body.library.degraded_roots || []).concat(
        (body.library.per_root || [])
          .map(function (count, index) {
            return count === 0 ? (body.library.roots || [])[index] : null;
          })
          .filter(function (r) { return r; })
      );
      Array.prototype.forEach.call(roots, function (root) {
        var p = el("p", "error");
        p.setAttribute("role", "status");
        p.textContent = "ライブラリルートに問題があります: " + root;
        nodes.push(p);
      });
      }
    }
    if (!nodes.length) return null;
    var box = el("div", "health-banner-messages");
    nodes.forEach(function (n) { box.appendChild(n); });
    return box;
  }

  var statusRetryTimer = null;
  function scheduleStatusRefresh() {
    /* One retry at a time; it re-arms itself only while the scan is still running. */
    if (statusRetryTimer) return;
    statusRetryTimer = window.setTimeout(function () {
      statusRetryTimer = null;
      fetch("/api/status", { credentials: "same-origin" })
        .then(function (response) { return response.ok ? response.json() : null; })
        .then(function (body) { if (body) updateHealthBanner(body); })
        .catch(function () { scheduleStatusRefresh(); });
    }, 10000);
  }

  function updateHealthBanner(body) {
    var mount = document.getElementById("health-banner");
    if (!mount) return;
    mount.textContent = "";
    var banner = healthBanner(body);
    if (banner) mount.appendChild(banner);
  }

  /* The pool count before any message: the scheduler's table as the server last saw it,
   * and the health banner's first paint. A failure here is silent on purpose -- the stream
   * is the loud channel, and a page that cannot reach `/api/status` once will hear about it
   * there instead. */
  fetch("/api/status", { credentials: "same-origin" })
    .then(function (response) {
      return response.ok ? response.json() : null;
    })
    .then(function (body) {
      if (body && body.pool) {
        poolText = body.pool.ripping + "/" + body.pool.limit + " ripping";
        renderStreamLabel();
      }
      if (body) updateHealthBanner(body);
    })
    .catch(function () {
      /* No pool line rather than a broken page; socket messages carry it when available. */
    });

  var body = document.getElementById("queue-body");
  if (!body) return;

  var logPane = document.getElementById("log");
  var state = document.getElementById("stream-state");
  var queueTools = document.getElementById("queue-tools");
  var queueSearch = document.getElementById("queue-search");
  var queueStatus = document.getElementById("queue-status-filter");
  var queueVisibleCount = document.getElementById("queue-visible-count");
  var queueTableWrap = document.getElementById("queue-table-wrap");
  var queueEmpty = document.getElementById("queue-empty");
  var queueNoResults = document.getElementById("queue-no-results");
  var queueSummary = document.getElementById("queue-summary");
  var queueWindow = document.getElementById("queue-window");
  var queueLoadMore = document.getElementById("queue-load-more");
  var activeCursor = queueWindow && queueWindow.dataset.afterId
    ? Number(queueWindow.dataset.afterId)
    : null;
  var activeHasMore = Boolean(queueWindow && queueWindow.dataset.hasMore === "true");
  var loadingMore = false;
  var loadMoreTimer = null;
  var statsFill = document.getElementById("stats-fill");
  var statsTrack = document.getElementById("stats-track");
  var statsLabel = document.getElementById("stats-progress-label");
  var jobs = new Map();
  var jobRevisions = new Map();
  var queueCounts = null;
  var historyLoadedIds = new Set();
  var historyBeforeId = null;
  var historyHasMore = false;
  var historyLoading = false;
  var historyTools = document.getElementById("queue-history-tools");
  var historyButton = document.getElementById("queue-load-history");
  var historyState = document.getElementById("queue-history-state");
  var pauseButton = document.getElementById("queue-pause");
  var resumeButton = document.getElementById("queue-resume");
  var pauseState = document.getElementById("queue-pause-state");
  // The server rendered the buttons for the state it was in, so the page starts from that.
  var queuePaused = Boolean(resumeButton && !resumeButton.hidden);
  function setQueuePaused(paused) {
    queuePaused = Boolean(paused);
    if (pauseButton) pauseButton.hidden = queuePaused;
    if (resumeButton) resumeButton.hidden = !queuePaused;
    if (pauseState) pauseState.textContent = queuePaused ? "Paused — running downloads will finish." : "";
    renderOverview();
  }
  if (historyTools) {
    historyBeforeId = Number(historyTools.dataset.beforeId) || null;
    historyHasMore = historyTools.dataset.hasMore === "true";
  }

  // -- rows ---------------------------------------------------------------

  function el(tag, className, text) {
    var node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  /* The progress cell, as `job_row.html` renders it: a percentage first and the bar
   * second. The number is text and the bar is a position, and the two together are what a
   * reader needs -- a bar alone cannot distinguish 62% from 63%, and `<progress>` with no
   * `value` is an indeterminate bar that claims progress it does not have.
   *
   * `Math.round` is round-half-up, which is what the template's `100 * progress + 0.5` then
   * truncate gives too. The two have to agree because `upsertRow` rebuilds this cell from
   * JSON on every stream frame: Jinja's own `round(0)` is round-half-to-even, so 0.625
   * would have rendered 62 on first paint and 63 one frame later, a percentage that moves
   * with no progress behind it. */
  function progressBar(fraction) {
    var bar = el("span", "pbar");
    var fill = el("span", "pbar-fill");
    fill.style.width = Math.max(0, Math.min(1, fraction)) * 100 + "%";
    bar.appendChild(fill);
    return bar;
  }

  function indeterminateBar() {
    // The vendor has no total for an HLS track (Task.total_bytes stays 0), so the fraction is
    // genuinely unknown. A bar that visibly moves says "working" without inventing a
    // percentage; the bytes beside it are the measured part of the transfer.
    var bar = el("span", "pbar indeterminate");
    bar.appendChild(el("span", "pbar-fill"));
    return bar;
  }

  function progressCell(job) {
    var td = el("td", "progress");
    var fraction = job.progress;
    if (fraction !== null && fraction !== undefined) {
      td.appendChild(el("span", "pct", Math.round(100 * fraction) + "%"));
      td.appendChild(progressBar(fraction));
      if (job.bytes_total) {
        td.appendChild(
          el("span", "muted small", " " + formatBytes(job.bytes_done) + " / " + formatBytes(job.bytes_total))
        );
      } else if (job.bytes_done) {
        td.appendChild(el("span", "muted small", " " + formatBytes(job.bytes_done)));
      }
    } else if (job.status === "running") {
      var estimate = job.estimated_bytes;
      if (estimate) {
        // The wrapper has no total for HLS, so the denominator is the catalogue duration
        // times the codec's nominal rate. It is labelled `~`/`est.` rather than presented as
        // a measurement, and the bar stops at 99% until the job is done -- an estimate that
        // happens to be low must not claim completion.
        var estimateRatio = Math.min(0.99, (job.bytes_done || 0) / estimate);
        td.appendChild(el("span", "pct", "~" + Math.round(100 * estimateRatio) + "%"));
        td.appendChild(progressBar(estimateRatio));
        td.appendChild(
          el("span", "muted small",
             " ~" + formatBytes(job.bytes_done || 0) + " / ~" + formatBytes(estimate) + " (est.)")
        );
      } else {
        td.appendChild(indeterminateBar());
        td.appendChild(el("span", "muted small", " " + formatBytes(job.bytes_done || 0)));
      }
    } else {
      td.appendChild(el("span", "muted", "—"));
    }
    return td;
  }

  /* The matched paths, one list item each.
   *
   * `skip_reason` is the literal `duplicate:` followed by one or more root-qualified absolute
   * paths -- each `roots[root_index] / relpath`, so it opens in a file browser -- joined with
   * `|`. It used to carry a bare relpath instead, which does not resolve once more than one
   * library root is configured; see `DuplicateHit.resolved`. The paths are the only evidence a
   * `loose` match can be adjudicated against -- so they are shown individually rather than
   * as the raw string, and each is text.
   */
  function detailCell(job) {
    var td = el("td", "detail");
    if (job.status === "skipped" && job.skip_reason) {
      td.appendChild(el("span", "muted", "already on disk at"));
      var ul = el("ul", "paths");
      String(job.skip_reason).replace(/^duplicate:/, "").split("|").forEach(function (path) {
        if (!path) return;
        var li = el("li");
        li.appendChild(el("code", null, path));
        var copy = el("button", "copy", "copy");
        copy.type = "button";
        copy.dataset.action = "copy-text";
        copy.dataset.text = path;
        copy.title = "copy this path";
        li.appendChild(copy);
        ul.appendChild(li);
      });
      td.appendChild(ul);
    } else if (job.error) {
      td.appendChild(el("span", "error-text", job.error));
    }
    // Nothing for a row with neither: the link to its source is on the group header above
    // it, once per batch, where every row used to repeat it. `job_row.html` agrees.
    return td;
  }

  function actionsCell(job) {
    var td = el("td", "actions");
    var button;
    if (["done", "failed", "skipped", "cancelled"].indexOf(job.status) !== -1) {
      button = el("button", null, "Retry");
      button.type = "button";
      button.dataset.action = "job-retry";
    } else if (job.status === "queued" || job.status === "waiting") {
      button = el("button", null, "Cancel");
      button.type = "button";
      button.dataset.action = "job-cancel";
    }
    if (button) {
      button.dataset.jobId = job.id;
      td.appendChild(button);
    }
    return td;
  }

  /* The finished set, in one place. `job_row.html` encodes the same four statuses and the
   * two have to agree, because the browser rebuilds every row from JSON on the first stream
   * frame -- so a row the server rendered correctly is replaced by one this function built.
   * `test_the_scripts_row_builder_agrees_with_the_template` is what keeps them in step. */
  var FINISHED_STATUSES = ["done", "failed", "skipped", "cancelled"];
  var QUEUE_STATUS_ORDER = ["queued", "waiting", "running", "done", "failed", "skipped", "cancelled"];

  function updateQueueSummary() {
    if (!queueSummary) return;
    var counts = Object.create(null);
    if (queueCounts) {
      Object.keys(queueCounts).forEach(function (status) {
        if (status !== "total") counts[status] = queueCounts[status];
      });
    } else {
      body.querySelectorAll("tr[data-job-id]").forEach(function (row) {
        var status = row.querySelector(".status-cell .status");
        if (!status) return;
        var name = status.textContent.trim();
        counts[name] = (counts[name] || 0) + 1;
      });
    }
    var statuses = QUEUE_STATUS_ORDER.concat(Object.keys(counts).filter(function (status) {
      return QUEUE_STATUS_ORDER.indexOf(status) === -1;
    }));
    queueSummary.textContent = "";
    statuses.forEach(function (status) {
      if (!counts[status]) return;
      var button = el("button", "count");
      button.type = "button";
      button.dataset.count = status;
      button.dataset.action = "filter-status";
      button.dataset.status = status;
      button.setAttribute("aria-pressed", queueStatus && queueStatus.value === status ? "true" : "false");
      button.title = "Filter the queue to " + status + " jobs";
      button.appendChild(el("span", "count-n", counts[status]));
      button.appendChild(document.createTextNode(" " + status));
      queueSummary.appendChild(button);
    });
  }

  /* -- the overview: what is left, how fast it is going, and roughly when it will be done --
   *
   * "N to go" is the counts' own arithmetic. The rate is read from the tracks this page has
   * seen finish -- the snapshot's recent history, then every live finish -- over the last
   * fifteen minutes, and the estimate is what is left over that rate. Nothing is claimed
   * from fewer than three finishes or less than a minute of them: the first track of a
   * session says nothing about the next hundred, and a burst of instant duplicate skips says
   * even less. With nothing running -- paused, or a wrapper that is down -- there is no
   * estimate at all, because nothing is moving to estimate from.
   *
   * The tab's title carries what is left as well, so a queue in a background tab can be read
   * off the tab strip.
   */
  var queueOverview = document.getElementById("queue-overview");
  var baseTitle = document.title;
  var RATE_WINDOW_MS = 15 * 60 * 1000;
  var RATE_STATUSES = ["done", "skipped", "failed"];
  // job id -> when it finished. Keyed by id, so the snapshot that seeds it and the frame that
  // announces the same finish count it once.
  var recentFinishes = new Map();

  function noteFinish(job, seenAt) {
    if (!job || RATE_STATUSES.indexOf(job.status) === -1 || recentFinishes.has(job.id)) return;
    var now = Date.now();
    var at = Date.parse(job.finished_at || "");
    if (isNaN(at)) at = seenAt;
    if (typeof at !== "number" || isNaN(at)) return;
    // The hub's clock a little ahead of this one must not put a finish in the future.
    if (at > now) at = now;
    if (now - at > RATE_WINDOW_MS) return;
    recentFinishes.set(job.id, at);
  }

  function finishRate(now) {
    var oldest = Infinity;
    recentFinishes.forEach(function (at, id) {
      if (now - at > RATE_WINDOW_MS) recentFinishes.delete(id);
      else if (at < oldest) oldest = at;
    });
    if (recentFinishes.size < 3 || now - oldest < 60000) return null;
    return recentFinishes.size / ((now - oldest) / 60000);
  }

  function formatDuration(minutes) {
    if (minutes < 60) return Math.max(1, Math.round(minutes)) + " min";
    var hours = Math.floor(minutes / 60);
    var rest = Math.round(minutes - hours * 60);
    if (hours < 48) return hours + " h" + (rest ? " " + rest + " min" : "");
    return Math.round(hours / 24) + " days";
  }

  function renderOverview() {
    if (!queueCounts) return;
    var running = queueCounts.running || 0;
    var remaining = (queueCounts.queued || 0) + (queueCounts.waiting || 0) + running;
    var parts = [];
    if (!remaining) {
      parts.push("Nothing left to download");
    } else {
      parts.push(remaining.toLocaleString() + " to go");
      if (queuePaused) {
        parts.push("paused");
      } else if (running) {
        var rate = finishRate(Date.now());
        if (rate) {
          var minutes = remaining / rate;
          parts.push((rate >= 10 ? Math.round(rate) : rate.toFixed(1)) + " tracks/min");
          parts.push(minutes < 1 ? "under a minute left" : "about " + formatDuration(minutes) + " left");
        }
      }
    }
    if (queueOverview) queueOverview.textContent = parts.join(" · ");
    // Drained while the tab was in the background: the title says so until it is looked at.
    // Browser notifications would need a secure context, which a hub on plain LAN HTTP is
    // not, so the tab strip is the channel that is always there.
    if (lastRemaining > 0 && remaining === 0 && document.hidden) drainedUnseen = true;
    lastRemaining = remaining;
    if (remaining) drainedUnseen = false;
    document.title = remaining
      ? (queuePaused ? "⏸ " : "") + "(" + remaining.toLocaleString() + ") " + baseTitle
      : (drainedUnseen ? "✓ Finished · " : "") + baseTitle;
  }

  var lastRemaining = 0;
  var drainedUnseen = false;
  document.addEventListener("visibilitychange", function () {
    if (document.hidden || !drainedUnseen) return;
    drainedUnseen = false;
    renderOverview();
  });

  /* The age label. `created_at` is already in the job JSON -- `asdict(Job)`, and the column
   * was made browser-parseable for exactly this -- and the label ticks every five seconds
   * below so "waiting 40s" does not lie about a job that has waited two minutes. It hangs
   * off the title cell rather than joining the column contract: the td list
   * `test_the_scripts_row_builder_agrees_with_the_template` compares is the row's, and the
   * server-rendered rows lose the span on the first snapshot like everything else.
   */
  function ago(iso) {
    var then = new Date(iso).getTime();
    if (isNaN(then)) return "now";
    var secs = Math.floor((Date.now() - then) / 1000);
    if (secs < 0) secs = 0;
    if (secs < 60) return secs + "s";
    var mins = Math.floor(secs / 60);
    if (mins < 60) return mins + "m";
    var hours = Math.floor(mins / 60);
    if (hours < 24) return hours + "h " + (mins % 60) + "m";
    return Math.floor(hours / 24) + "d " + (hours % 24) + "h";
  }

  function ageSpan(job) {
    var span = el("span", "ago", " " + ago(job.created_at));
    span.title = "enqueued " + job.created_at;
    span.dataset.at = job.created_at;
    return span;
  }

  function buildRow(job) {
    var tr = el("tr", "status-" + job.status);
    tr.id = "job-" + job.id;
    tr.dataset.jobId = job.id;
    if (job.parent_url) {
      tr.dataset.parentUrl = job.parent_url;
      tr.dataset.parentType = job.parent_type || "group";
    }
    tr.dataset.finished = FINISHED_STATUSES.indexOf(job.status) === -1 ? "0" : "1";

    var status = el("td", "status-cell");
    status.appendChild(el("span", "status status-" + job.status, job.status));

    // The order is the template's: the title leads and the database rowid is last, because
    // the id is what the buttons address and not what a reader is looking for.
    tr.appendChild(el("td", "title", job.title || "(no title)"));
    tr.appendChild(status);
    tr.appendChild(el("td", "num", job.codec));
    tr.appendChild(progressCell(job));
    tr.appendChild(detailCell(job));
    tr.appendChild(el("td", "num muted", job.id));
    tr.appendChild(actionsCell(job));
    if (job.created_at) tr.children[0].appendChild(ageSpan(job));
    return tr;
  }

  function bumpJobRevision(id) {
    jobRevisions.set(id, (jobRevisions.get(id) || 0) + 1);
  }

  function upsertIfUnchanged(job, revision) {
    if (job && (jobRevisions.get(job.id) || 0) === revision) upsertRow(job);
  }

  function upsertRow(job) {
    bumpJobRevision(job.id);
    var previous = jobs.get(job.id);
    jobs.set(job.id, job);
    var row = document.getElementById("job-" + job.id);
    var fresh = buildRow(job);
    if (row && previous && previous.status === job.status && previous.parent_url === job.parent_url) {
      /* An in-place change -- in practice a progress tick, which arrives ten times a second
       * per rip. Same status and same group, so the summary counts and the group headers are
       * what they were, and the one filter input that can have moved is the row's own text.
       * So the row is filtered alone: the full pass below walks every row, and on a queued
       * discography at forty frames a second that walk was the page's whole frame budget.
       * A row whose visibility -- or whose match, which its group header follows -- did flip
       * still takes the full pass, which is what keeps the header and the counts honest. */
      var wasHidden = row.hidden;
      var wasMatch = row.queueMatch;
      body.replaceChild(fresh, row);
      filterRow(fresh, queueQuery(), statusFilter(), finishedVisible());
      if (fresh.hidden !== wasHidden || fresh.queueMatch !== wasMatch) applyQueueFilters();
      return;
    }
    if (row) body.replaceChild(fresh, row);
    else body.appendChild(fresh);
    updateQueueSummary();
    // A new id can open a new group, so the headers are re-derived before the filters.
    syncGroupHeaders();
    // Re-apply search, status and finished filters whenever a live row changes.
    applyQueueFilters();
  }

  function removeJobs(ids) {
    (ids || []).forEach(function (id) {
      bumpJobRevision(id);
      jobs.delete(id);
      var row = document.getElementById("job-" + id);
      if (row) row.remove();
    });
    updateQueueSummary();
    // A row set can empty a group; its header goes with it.
    syncGroupHeaders();
    applyQueueFilters();
  }

  var hydratingJobs = new Map();

  function hydrateJobs(ids) {
    var wanted = [];
    var waiting = [];
    var seen = new Set();
    (ids || []).forEach(function (id) {
      if (seen.has(id) || jobs.has(id)) return;
      seen.add(id);
      var pending = hydratingJobs.get(id);
      if (pending) waiting.push(pending);
      else wanted.push(id);
    });
    if (!wanted.length) return Promise.all(waiting);
    var pendingRequest;
    var chunks = [];
    for (var start = 0; start < wanted.length; start += 500) {
      chunks.push(wanted.slice(start, start + 500));
    }
    pendingRequest = Promise.all(chunks.map(function (chunk) {
      var params = chunk.map(function (id) { return "ids=" + encodeURIComponent(id); }).join("&");
      return fetch("/api/jobs/lookup?" + params, { credentials: "same-origin" }).then(function (response) {
        if (!response.ok) throw new Error("queue refresh failed with " + response.status);
        return response.json();
      }).then(function (data) {
        (data.jobs || []).forEach(function (job) {
          // A WebSocket update may have overtaken this request. Never replace a newer live
          // row with the older copy from an ID lookup.
          if (!jobs.has(job.id)) upsertRow(job);
        });
      });
    }))
      .catch(function () {
        log("Could not refresh the requested rows; reconnecting will reload the queue.");
      })
      .finally(function () {
        wanted.forEach(function (id) {
          if (hydratingJobs.get(id) === pendingRequest) hydratingJobs.delete(id);
        });
      });
    wanted.forEach(function (id) { hydratingJobs.set(id, pendingRequest); });
    return Promise.all(waiting.concat([pendingRequest]));
  }

  /* A snapshot replaces the active/recent window. Older terminal pages are rehydrated by ID
   * after reconnect so rows deleted while offline do not survive as stale client-side cache. */
  function updateHistoryWindow(data, reconnect) {
    var previousCursor = historyBeforeId;
    var previousHasMore = historyHasMore;
    var hadLoadedHistory = historyLoadedIds.size > 0;
    if (!hadLoadedHistory || !reconnect) {
      historyBeforeId = data.history_before_id || null;
      historyHasMore = Boolean(data.history_has_more);
    } else {
      historyBeforeId = previousCursor;
      historyHasMore = previousHasMore;
    }
    if (historyTools) {
      historyTools.hidden = !historyHasMore;
      historyTools.dataset.beforeId = historyBeforeId || "";
      historyTools.dataset.hasMore = historyHasMore ? "true" : "false";
    }
  }

  function replaceRows(list) {
    jobs.forEach(function (_job, id) { bumpJobRevision(id); });
    jobs.clear();
    body.textContent = "";
    list.forEach(function (job) {
      bumpJobRevision(job.id);
      jobs.set(job.id, job);
      body.appendChild(buildRow(job));
    });
    updateQueueSummary();
    syncGroupHeaders();
    applyQueueFilters();
  }

  function sortQueueRows() {
    Array.prototype.slice.call(body.querySelectorAll("tr[data-job-id]"))
      .sort(function (a, b) { return Number(a.dataset.jobId) - Number(b.dataset.jobId); })
      .forEach(function (row) { body.appendChild(row); });
    syncGroupHeaders();
  }

  /* A batch's readable name, from its own URL: Apple puts a slug of the title before the
   * id (`/jp/album/<slug>/<id>`, percent-encoded outside ASCII), and that slug is the one
   * human-readable thing a job row holds about its batch. `group_name` in `hub/api` is the
   * same rule for the headers the server renders; a URL with no slug is shown as itself. */
  var GROUP_KINDS = ["song", "album", "artist", "playlist", "music-video"];

  function groupName(url) {
    var parts;
    try {
      parts = new URL(url).pathname.split("/");
    } catch (err) {
      return url;
    }
    for (var i = 0; i < parts.length - 2; i++) {
      if (GROUP_KINDS.indexOf(parts[i]) === -1) continue;
      try {
        var name = decodeURIComponent(parts[i + 1]).replace(/-/g, " ").trim();
        if (name) return name;
      } catch (err) {
        /* A malformed escape is not a name; fall through to the URL itself. */
      }
    }
    return url;
  }

  /* What a header says about its rows: the states they are in, most pressing first. It
   * counts the rows on the page -- every active row, and the finished ones the history window
   * has loaded -- so it names states rather than claiming a batch total it cannot see. */
  var GROUP_SUMMARY_ORDER = ["running", "queued", "waiting", "failed", "done", "skipped", "cancelled"];

  function groupSummary(counts) {
    var parts = [];
    GROUP_SUMMARY_ORDER.forEach(function (status) {
      if (counts[status]) parts.push(counts[status] + " " + status);
    });
    return parts.join(" · ");
  }

  /* Group headers are derived from the rows, and the rows are the truth: the same
     reconcile after every snapshot, upsert-sort, or history load. A header is
     removed and re-added so a batch that changes parent -- or a row set that leaves
     the header orphaned -- cannot strand a stale control on the page.

     Each header offers only the operations that would do something: "Cancel queued" while
     the batch has queued or waiting rows, "Re-queue failed" while it has failed ones. The
     layout is a `div` inside the cell, never the cell: a `td` with `display: flex` stops
     being a table cell and loses its `colspan`, which is how the headers used to collapse
     into the first column. */
  function groupHeaderRow(parentUrl, parentType, counts) {
    var tr = el("tr", "group-header");
    tr.dataset.parentUrl = parentUrl;
    var td = el("td", null);
    td.colSpan = 7;
    var bar = el("div", "group-bar");
    var toggle = el("button", "group-toggle");
    toggle.type = "button";
    toggle.dataset.action = "toggle-group";
    toggle.dataset.parentUrl = parentUrl;
    bar.appendChild(toggle);
    bar.appendChild(el("span", "group-kind", parentType || "group"));
    // `href` is set as a property, never concatenated into markup: the URL came from the
    // server, and a string built here is a string nobody has escaped.
    var link = el("a", "group-url", groupName(parentUrl));
    link.href = parentUrl;
    link.rel = "noreferrer noopener";
    link.title = parentUrl;
    bar.appendChild(link);
    bar.appendChild(el("span", "group-counts", groupSummary(counts)));
    var actions = el("span", "group-actions");
    var cancel = el("button", null, "Cancel queued");
    cancel.type = "button";
    cancel.dataset.action = "cancel-group";
    cancel.dataset.parentUrl = parentUrl;
    cancel.hidden = !(counts.queued || counts.waiting);
    actions.appendChild(cancel);
    var requeue = el("button", null, "Re-queue failed");
    requeue.type = "button";
    requeue.dataset.action = "requeue-failed-group";
    requeue.dataset.parentUrl = parentUrl;
    requeue.hidden = !counts.failed;
    actions.appendChild(requeue);
    bar.appendChild(actions);
    td.appendChild(bar);
    tr.appendChild(td);
    paintGroupToggle(tr);
    return tr;
  }

  function syncGroupHeaders() {
    Array.prototype.slice.call(body.querySelectorAll(":scope > tr.group-header"))
      .forEach(function (row) { body.removeChild(row); });
    var rows = Array.prototype.slice.call(body.querySelectorAll("tr[data-job-id]"));
    // Each run of one parent URL, with the states of the rows in it, before any header is
    // inserted -- a header has to know its whole run to say what is in it.
    var runs = [];
    var run = null;
    rows.forEach(function (row) {
      var parent = row.dataset.parentUrl;
      if (!parent) {
        run = null;
        return;
      }
      if (!run || run.parent !== parent) {
        run = { parent: parent, type: row.dataset.parentType, first: row, counts: Object.create(null) };
        runs.push(run);
      }
      var job = jobs.get(Number(row.dataset.jobId));
      var cell = job ? null : row.querySelector(".status-cell .status");
      var status = job ? job.status : (cell ? cell.textContent.trim() : "");
      run.counts[status] = (run.counts[status] || 0) + 1;
    });
    runs.forEach(function (each) {
      body.insertBefore(groupHeaderRow(each.parent, each.type, each.counts), each.first);
    });
  }

  /* Groups the reader has folded away, by parent URL. The headers are rebuilt from the rows
   * on every snapshot and status change; the reader's choice is kept here, so it survives
   * them. A folded group's rows still match the filters -- they are only out of sight --
   * which is what keeps its header on the page to be opened again. */
  var collapsedGroups = new Set();
  var groupsToggle = document.querySelector('[data-action="queue-toggle-groups"]');

  function paintGroupToggle(header) {
    var toggle = header.querySelector(".group-toggle");
    if (!toggle) return;
    var collapsed = collapsedGroups.has(header.dataset.parentUrl);
    var name = header.querySelector(".group-url");
    toggle.textContent = collapsed ? "▸" : "▾";
    toggle.setAttribute("aria-expanded", collapsed ? "false" : "true");
    // The glyph is for the eye; a screen reader is told what the button folds.
    toggle.setAttribute("aria-label", (collapsed ? "Expand " : "Collapse ") + (name ? name.textContent : "group"));
    toggle.title = collapsed ? "Expand this group" : "Collapse this group";
  }

  function paintGroupToggles() {
    body.querySelectorAll(":scope > tr.group-header").forEach(paintGroupToggle);
    if (groupsToggle) {
      var folded = collapsedGroups.size > 0;
      groupsToggle.setAttribute("aria-pressed", folded ? "true" : "false");
      groupsToggle.textContent = folded ? "Expand groups" : "Collapse groups";
    }
  }

  function toggleGroup(parentUrl) {
    if (collapsedGroups.has(parentUrl)) collapsedGroups.delete(parentUrl);
    else collapsedGroups.add(parentUrl);
    paintGroupToggles();
    applyQueueFilters();
  }

  /* Fold every group on the page, or open every folded one. "Collapse groups" turns a queue
   * of a few thousand rows into one line per album -- its name and where its tracks stand. */
  function setGroupsCollapsed(collapsed) {
    collapsedGroups.clear();
    if (collapsed) {
      body.querySelectorAll(":scope > tr.group-header").forEach(function (header) {
        collapsedGroups.add(header.dataset.parentUrl);
      });
    }
    paintGroupToggles();
    applyQueueFilters();
  }

  function loadHistory() {
    if (historyLoading || !historyHasMore || !historyBeforeId) return;
    historyLoading = true;
    if (historyButton) historyButton.disabled = true;
    if (historyState) historyState.textContent = "Loading…";
    fetch("/api/jobs/history?before_id=" + encodeURIComponent(historyBeforeId), {
      credentials: "same-origin",
    }).then(function (response) {
      if (!response.ok) throw new Error("History request failed (" + response.status + ")");
      return response.json();
    }).then(function (data) {
      (data.jobs || []).forEach(function (job) {
        historyLoadedIds.add(job.id);
        upsertRow(job);
      });
      sortQueueRows();
      historyBeforeId = data.before_id || historyBeforeId;
      historyHasMore = Boolean(data.has_more);
      if (historyTools) {
        historyTools.hidden = !historyHasMore;
        historyTools.dataset.beforeId = historyBeforeId || "";
        historyTools.dataset.hasMore = historyHasMore ? "true" : "false";
      }
      if (historyState) historyState.textContent = data.jobs.length + " older job(s) loaded";
    }).catch(function (error) {
      if (historyState) historyState.textContent = error.message;
    }).finally(function () {
      historyLoading = false;
      if (historyButton) historyButton.disabled = false;
    });
  }

  var countRefreshTimer = null;
  function refreshQueueCounts() {
    window.clearTimeout(countRefreshTimer);
    countRefreshTimer = window.setTimeout(function () {
      fetch("/api/jobs/counts", { credentials: "same-origin" }).then(function (response) {
        return response.ok ? response.json() : null;
      }).then(function (data) {
        if (data && data.counts) {
          queueCounts = data.counts;
          updateQueueSummary();
          renderOverview();
        }
      }).catch(function () { /* The live row still renders if a count refresh is offline. */ });
    }, 250);
  }

  /* The queue table is a **window** of the active rows, oldest first, plus the recent
   * terminal page. A 36k queue rendered and streamed whole was minutes of HTML and a frozen
   * tab. As the window's rows finish, `scheduleLoadMore` slides it forward with the cursor the
   * page and the snapshot carry, so the table always shows the work the queue will run next
   * without ever materialising the whole list. "Load more" is the manual fallback when a
   * failure or a long pause left a gap.
   */
  function activeRowCount() {
    var count = 0;
    jobs.forEach(function (job) {
      if (job.status === "queued" || job.status === "waiting" || job.status === "running") {
        count += 1;
      }
    });
    return count;
  }

  function syncWindowCursor() {
    if (!queueWindow) return;
    queueWindow.dataset.afterId = activeCursor === null ? "" : String(activeCursor);
    queueWindow.dataset.hasMore = activeHasMore ? "true" : "false";
  }

  function scheduleLoadMore() {
    if (!activeHasMore || loadingMore || loadMoreTimer) return;
    loadMoreTimer = window.setTimeout(function () {
      loadMoreTimer = null;
      if (!activeHasMore || loadingMore) return;
      // Fill only when the table is running low; otherwise the next completion will ask.
      if (activeRowCount() < 150) loadMoreActive();
    }, 500);
  }

  function loadMoreActive() {
    if (!activeHasMore || loadingMore) return Promise.resolve();
    loadingMore = true;
    var url =
      "/api/jobs/active?limit=500" +
      (activeCursor !== null ? "&after_id=" + activeCursor : "");
    return requestJson(url)
      .then(function (result) {
        if (!result.ok || !result.data) return;
        (result.data.jobs || []).forEach(function (job) { upsertRow(job); });
        activeCursor = result.data.after_id === undefined ? activeCursor : result.data.after_id;
        activeHasMore = Boolean(result.data.has_more);
        syncWindowCursor();
        if (!activeHasMore) {
          if (queueLoadMore) queueLoadMore.hidden = true;
          var note = document.getElementById("queue-window-note");
          if (note) note.textContent = "The whole active queue is shown.";
        }
        sortQueueRows();
        updateQueueSummary();
        applyQueueFilters();
      })
      .catch(function () {
        /* The manual button is still there: a failed page is a retry, not lost data. */
      })
      .finally(function () {
        loadingMore = false;
      });
  }

  /* -- the dashboard -------------------------------------------------------
   *
   * `/api/stats` is the one round trip: counts, the 1/5/15-minute rates, the 30-minute series,
   * disk and lanes. Everything here is a text write plus one SVG rebuild, so a five-second
   * refresh costs nothing next to the WebSocket traffic the page already carries.
   */
  function formatBytes(bytes) {
    if (bytes === null || bytes === undefined || isNaN(bytes)) return "\u2014";
    var units = ["B", "KB", "MB", "GB", "TB"];
    var value = Number(bytes);
    var index = 0;
    while (value >= 1024 && index < units.length - 1) {
      value /= 1024;
      index += 1;
    }
    var text = index === 0 || value >= 10 ? Math.round(value) : value.toFixed(1);
    return text + " " + units[index];
  }

  function statsText(id, text) {
    var node = document.getElementById(id);
    if (node) node.textContent = text;
  }

  function drawSpark(series) {
    var svg = document.getElementById("stats-chart");
    if (!svg) return;
    while (svg.firstChild) svg.removeChild(svg.firstChild);
    var width = svg.clientWidth || 600;
    var height = svg.clientHeight || 56;
    svg.setAttribute("viewBox", "0 0 " + width + " " + height);
    var ns = "http://www.w3.org/2000/svg";
    var max = 1;
    series.forEach(function (bucket) { max = Math.max(max, bucket.done || 0); });
    var slot = width / Math.max(1, series.length);
    var barWidth = Math.max(1, slot * 0.7);
    series.forEach(function (bucket, index) {
      var value = bucket.done || 0;
      var barHeight = Math.round((value / max) * (height - 2));
      var rect = document.createElementNS(ns, "rect");
      rect.setAttribute("x", (index * slot + (slot - barWidth) / 2).toFixed(1));
      rect.setAttribute("y", String(height - barHeight));
      rect.setAttribute("width", barWidth.toFixed(1));
      rect.setAttribute("height", String(value ? Math.max(2, barHeight) : 0));
      rect.setAttribute("rx", "1");
      var title = document.createElementNS(ns, "title");
      var at = new Date(bucket.minute + ":00Z");
      title.textContent =
        (isNaN(at) ? bucket.minute : at.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })) +
        ": " + value + " saved";
      rect.appendChild(title);
      svg.appendChild(rect);
    });
  }

  function refreshStats() {
    return fetch("/api/stats", { credentials: "same-origin" })
      .then(function (response) { return response.ok ? response.json() : null; })
      .then(function (stats) {
        if (!stats) return;
        var counts = stats.counts || {};
        var remaining =
          (counts.queued || 0) + (counts.waiting || 0) + (counts.running || 0);
        var total = counts.total || 0;
        var processed = Math.max(0, total - remaining);
        var percent = total ? (processed / total) * 100 : 0;
        if (statsFill) statsFill.style.width = Math.min(100, percent).toFixed(1) + "%";
        if (statsTrack) statsTrack.setAttribute("aria-valuenow", String(Math.round(percent)));
        if (statsLabel) {
          statsLabel.textContent =
            processed.toLocaleString() + " / " + total.toLocaleString() + " processed (" +
            (percent ? percent.toFixed(percent < 10 ? 1 : 0) : "0") + "%) \u00b7 " +
            remaining.toLocaleString() + " remaining";
        }
        var savedRate = (stats.throughput.done_5m || 0) / 5;
        var processedRate = (stats.throughput.processed_5m || 0) / 5;
        statsText("stats-remaining", remaining.toLocaleString());
        statsText("stats-rate", savedRate.toFixed(1));
        statsText("stats-processed-rate", processedRate.toFixed(1));
        statsText(
          "stats-eta",
          remaining && processedRate > 0 ? formatDuration(remaining / processedRate) : "\u2014"
        );
        statsText("stats-running", (stats.pool ? stats.pool.ripping : 0) + "/" + (stats.pool ? stats.pool.limit : 0));
        statsText("stats-lanes", (stats.lanes ? stats.lanes.running : 0) + "/" + (stats.lanes ? stats.lanes.total : 0));
        statsText("stats-failed", (counts.failed || 0).toLocaleString());
        statsText("stats-disk", stats.disk ? formatBytes(stats.disk.free) + " free" : "\u2014");
        drawSpark(stats.per_minute || []);
      })
      .catch(function () {
        /* The next five-second beat tries again; a stale dashboard is not a broken queue. */
      });
  }

  // -- the stream ---------------------------------------------------------

  /* The log pane is `aria-live`, and it is also the only thing on the page that grows
   * without bound. A hub left open across a week of ripping appends a line per job, per
   * wrapper hiccup and per re-queue, so it keeps the last 2,000 lines, as whole lines --
   * trimming by length would leave a half-line at the top forever.
   *
   * One text node per line. `textContent +=` rebuilt the whole pane on every line -- a copy
   * of up to 2,000 lines, then a re-layout of all of them, for one new one -- and replacing
   * a live region's entire text hands a screen reader the entire text again. Appending a
   * node is constant work, announces only what was added, and makes the trim one
   * `removeChild` of the oldest line.
   *
   * **The scroll is once per painted frame, not once per line.** Reading `scrollHeight`
   * forces a synchronous layout of everything dirty on the page, and with progress frames
   * replacing rows that is the whole queue table: measured at ~30 ms a line against a
   * 3,000-row queue, so a chatty wrapper alone could hold the main thread. Deferred to
   * `requestAnimationFrame`, the layout is the one the browser was going to do to paint, and
   * a background tab -- where nothing paints -- does none until it is looked at again. */
  var LOG_LIMIT = 2000;
  var logScrollQueued = false;
  var logLatest = document.getElementById("log-latest");

  /* Following means "the pane is at its bottom", and only then does a new line scroll it.
   * A reader who scrolls up to read what the wrapper said a minute ago is left there --
   * the pane used to yank them back to the bottom on every line, which made the log
   * unreadable exactly while it was busiest -- and "Jump to latest" appears to take them
   * back. The pane's own scroll after a line is flagged, so measuring "at the bottom" is
   * only ever done for a scroll a person made. */
  var logFollowing = true;
  var logAutoScroll = false;

  if (logPane) {
    logPane.addEventListener("scroll", function () {
      if (logAutoScroll) {
        logAutoScroll = false;
        return;
      }
      logFollowing = logPane.scrollHeight - logPane.scrollTop - logPane.clientHeight < 8;
      if (logFollowing && logLatest) logLatest.hidden = true;
    });
  }

  function log(line) {
    if (!logPane) return;
    logPane.appendChild(document.createTextNode(line + "\n"));
    while (logPane.childNodes.length > LOG_LIMIT) logPane.removeChild(logPane.firstChild);
    if (!logFollowing) {
      if (logLatest) logLatest.hidden = false;
      return;
    }
    scrollLogToEnd();
  }

  function scrollLogToEnd() {
    if (logScrollQueued) return;
    logScrollQueued = true;
    window.requestAnimationFrame(function () {
      logScrollQueued = false;
      // Already there (or nothing to scroll): no scroll event would follow to clear the flag.
      if (logPane.scrollHeight - logPane.scrollTop - logPane.clientHeight < 1) return;
      logAutoScroll = true;
      logPane.scrollTop = logPane.scrollHeight;
    });
  }

  function followLog() {
    logFollowing = true;
    if (logLatest) logLatest.hidden = true;
    scrollLogToEnd();
  }

  /* This tab's copy only. The hub's recent log is untouched, and the numbering below keeps
   * a reconnect from putting the cleared lines back. */
  function clearLog() {
    if (!logPane) return;
    logPane.textContent = "";
    followLog();
  }

  /* The log's numbering, from the hub's recent log. A snapshot hands over the lines from
   * before this tab connected; each live line carries its number too, so after a reconnect
   * only the lines this tab missed are added, never one it already shows. A new `epoch` is
   * a new hub process, whose numbers start again. */
  var logEpoch = null;
  var logSeq = 0;

  function logFromSnapshot(recent) {
    if (!recent || !Array.isArray(recent.lines)) return;
    if (recent.epoch !== logEpoch) {
      if (logEpoch !== null) log("— the hub restarted —");
      logEpoch = recent.epoch;
      logSeq = 0;
    }
    recent.lines.forEach(function (entry) {
      if (entry.seq > logSeq) {
        logSeq = entry.seq;
        log(entry.line);
      }
    });
  }

  function logLiveLine(payload) {
    if (typeof payload.seq === "number") {
      if (payload.seq <= logSeq) return;
      logSeq = payload.seq;
    }
    log(payload.line);
  }

  /* `data-state` is what `#stream-state`'s dot colours itself from; the label is what a
   * reader gets. Setting the attribute rather than adding a `<span>` matters because the
   * label is written with `textContent`, which would delete a child node on the first
   * frame -- and the dot is then the one thing that survives a reconnect. */
  /* The stream's own line is where live state is allowed to speak, and the pool count
   * rides it: "live · 2/4 ripping" is one honest sentence, rebuilt rather than patched,
   * because `textContent` is what keeps filesystem-derived strings out of the markup.
   * The initial count comes from `/api/status` and does not wait for the stream -- the
   * pool is the scheduler's truth with or without a subscriber -- and a `pool` frame on
   * the jobs channel overtakes it the moment the table changes.
   */
  var streamBase = "connecting…";
  var poolText = "";

  function renderStreamLabel() {
    if (!state) return;
    state.textContent = poolText ? streamBase + " · " + poolText : streamBase;
  }

  function setStreamState(name, label) {
    if (!state) return;
    state.dataset.state = name;
    streamBase = label;
    renderStreamLabel();
  }

  function handle(event) {
    var payload;
    try {
      payload = JSON.parse(event.data);
    } catch (err) {
      return;
    }
    switch (payload.kind) {
      case "snapshot": {
        var reconnectingWithHistory = historyLoadedIds.size > 0;
        updateHistoryWindow(payload, reconnectingWithHistory);
        queueCounts = payload.counts || queueCounts;
        if (payload.active_after_id !== undefined) {
          activeCursor = payload.active_after_id;
          activeHasMore = Boolean(payload.active_has_more);
          syncWindowCursor();
        }
        if (payload.queue_paused !== undefined) setQueuePaused(payload.queue_paused);
        replaceRows(payload.jobs || []);
        if (queueCounts) updateQueueSummary();
        if (reconnectingWithHistory) hydrateJobs(Array.from(historyLoadedIds));
        // The hub's recent log first, so a tab opened after a failure can read it; then the
        // snapshot's finished rows, which are what the rate starts from.
        logFromSnapshot(payload.log);
        (payload.jobs || []).forEach(function (job) { noteFinish(job, NaN); });
        renderOverview();
        // The snapshot arrives on connect/reconnect: refresh the banner from the live
        // server so a wrapper or library that changed while the socket was down is
        // reflected. The wrapper frame carries live transitions; the snapshot carries
        // everything the socket missed.
        fetch("/api/status", { credentials: "same-origin" })
          .then(function (response) { return response.ok ? response.json() : null; })
          .then(function (body) { if (body) updateHealthBanner(body); })
          .catch(function () { /* a later snapshot or wrapper frame carries it */ });
        break;
      }
      case "job": {
        var previousJob = jobs.get(payload.job.id);
        var statusChanged = !previousJob || previousJob.status !== payload.job.status;
        if (
          !previousJob &&
          activeCursor !== null &&
          Number(payload.job.id) > Number(activeCursor)
        ) {
          /* Outside the window this tab has loaded. The scheduler publishes every row it
           * touches, and adding each one would rebuild the 36k page the window exists to
           * avoid. Counts still move; the row appears when "Load more" reaches it. */
          if (statusChanged) refreshQueueCounts();
          break;
        }
        upsertRow(payload.job);
        if (statusChanged) {
          noteFinish(payload.job, Date.now());
          refreshQueueCounts();
          if (FINISHED_STATUSES.indexOf(payload.job.status) !== -1) scheduleLoadMore();
        }
        break;
      }
      case "batch":
        // The batch carries ids, not row details. Hydrate just those rows over the REST API;
        // a later `job` message wins if the scheduler has already changed their state.
        (payload.created || []).forEach(function (id) {
          if (!jobs.has(id)) log("queued job #" + id);
        });
        hydrateJobs((payload.created || []).slice(0, 300));
        refreshQueueCounts();
        break;
      case "deleted":
        (payload.ids || []).forEach(function (id) { historyLoadedIds.delete(id); });
        removeJobs(payload.ids || []);
        refreshQueueCounts();
        break;
      case "library":
        if (payload.detail) log(payload.detail);
        break;
      case "pool":
        poolText = payload.ripping + "/" + payload.limit + " ripping";
        renderStreamLabel();
        break;
      case "queue-control":
        setQueuePaused(payload.paused);
        break;
      case "wrapper":
        log(
          payload.problem === null || payload.problem === undefined
            ? "the wrapper recovered"
            : "the wrapper is not ready: " + payload.problem
        );
        // The wrapper's problem is exactly the banner's subject; refresh the real
        // status rather than trusting the frame's summary (no cache, one probe).
        fetch("/api/status", { credentials: "same-origin" })
          .then(function (response) { return response.ok ? response.json() : null; })
          .then(function (body) { if (body) updateHealthBanner(body); })
          .catch(function () { /* the next frame or snapshot will carry it */ });
        break;
      case "log":
        logLiveLine(payload);
        break;
      default:
        break;
    }
  }

  var socket = null;
  var reconnectAttempt = 0;
  var openedAt = 0;

  function connectStream() {
    setStreamState(
      reconnectAttempt ? "reconnecting" : "connecting",
      reconnectAttempt ? "reconnecting…" : "connecting…"
    );
    openedAt = 0;
    var protocol = window.location.protocol === "https:" ? "wss://" : "ws://";
    socket = new WebSocket(protocol + window.location.host + "/api/jobs/ws");
    socket.addEventListener("open", function () {
      openedAt = Date.now();
      setStreamState("live", "live");
    });
    socket.addEventListener("message", handle);
    socket.addEventListener("close", function (event) {
      // Authentication and origin failures cannot recover without changing the page/session.
      if (event.code === 4401 || event.code === 4403) {
        setStreamState("disconnected", "session expired — reload the page");
        return;
      }
      // Reset the exponential backoff only after a stable connection. Immediate failures
      // therefore cannot turn into a tight reconnect loop.
      if (openedAt && Date.now() - openedAt >= 30000) reconnectAttempt = 0;
      var delay = Math.min(1000 * Math.pow(2, reconnectAttempt), 30000);
      reconnectAttempt = Math.min(reconnectAttempt + 1, 5);
      setStreamState("reconnecting", "reconnecting…");
      window.setTimeout(connectStream, delay + Math.random() * 500);
    });
    socket.addEventListener("error", function () {
      // Browsers follow an error with close; closing here makes that transition explicit.
      if (socket && socket.readyState < WebSocket.CLOSING) socket.close();
    });
  }

  connectStream();

  /* The age labels tick on a five-second beat, and only while the tab is visible -- a
   * backgrounded queue does not need a timer rewriting text nobody is reading. A snapshot
   * or an upsert rebuilds each row's span from `created_at` anyway, so the beat only ever
   * ages rows that are genuinely sitting in the table, and a row that changes state gets a
   * fresh label with the rest of its markup.
   */
  window.setInterval(function () {
    if (document.hidden) return;
    document.querySelectorAll("#queue-body .ago").forEach(function (span) {
      span.textContent = " " + ago(span.dataset.at);
    });
    // The rate is over a sliding window, so it moves with the clock as well as with frames.
    renderOverview();
    refreshStats();
  }, 5000);
  refreshStats();

  // -- actions ------------------------------------------------------------

  function requestJson(url, options) {
    return fetch(url, Object.assign({ credentials: "same-origin" }, options || {})).then(
      function (response) {
        return response.json().then(function (data) {
          return { ok: response.ok, status: response.status, data: data };
        });
      }
    );
  }

  function post(url, payload) {
    return requestJson(url, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload || {}),
    });
  }

  function showError(selector, text) {
    var node = document.querySelector(selector);
    if (!node) return;
    node.textContent = text || "";
    node.hidden = !text;
  }

  function readForm(form) {
    var out = {};
    new FormData(form).forEach(function (value, key) {
      out[key] = value;
    });
    return out;
  }

  document.addEventListener("click", function (event) {
    var target = event.target.closest("[data-action]");
    if (!target) return;
    var action = target.dataset.action;
    var jobId = target.dataset.jobId;

    if (action === "open-wrapper-state") {
      // The banner's "Details" is a link to a collapsed <details>; the jump alone leaves the
      // reason hidden, which is the state the operator was already stuck in.
      var card = document.getElementById("wrapper-state");
      if (card) card.open = true;
      return;
    }

    if (action === "queue-load-history") {
      loadHistory();
    } else if (action === "queue-load-more") {
      loadMoreActive();
    } else if (action === "filter-status") {
      var selectedStatus = target.dataset.status;
      if (queueStatus && selectedStatus) {
        queueStatus.value = queueStatus.value === selectedStatus ? "all" : selectedStatus;
        if (FINISHED_STATUSES.indexOf(queueStatus.value) !== -1) setFinishedVisible(true);
        else applyQueueFilters();
      }
    } else if (action === "queue-pause" || action === "queue-resume") {
      var paused = action === "queue-pause";
      post("/api/jobs/" + (paused ? "pause" : "resume")).then(function (result) {
        if (result.ok) setQueuePaused(result.data.paused);
        else log((result.data && result.data.detail) || "Queue control failed.");
      }).catch(function () { log("Could not reach the hub to change queue state."); });
    } else if (action === "wrapper-start") post("/api/wrapper/start").then(reload);
    else if (action === "lane-start") {
      // The lane-addressed retry: "start every lane" is a different action from "start
      // this one", and the lane card is where the operator is when they read the reason.
      post("/api/wrapper/lanes/" + target.dataset.laneIndex + "/start").then(reload);
    }
    else if (action === "wrapper-stop") post("/api/wrapper/stop").then(reload);
    else if (action === "wrapper-restart") post("/api/wrapper/restart").then(reload);
    else if (action === "wrapper-login") {
      var card = document.getElementById("login-card");
      if (card) card.hidden = !card.hidden;
    } else if (action === "job-cancel" && jobId) {
      var cancelRevision = jobRevisions.get(Number(jobId)) || 0;
      requestJson("/api/jobs/" + jobId, { method: "DELETE" }).then(function (result) {
        if (!result.ok) log((result.data && result.data.detail) || "the job could not be cancelled");
        else upsertIfUnchanged(result.data, cancelRevision);
      }).catch(function () { log("Could not reach the hub to cancel this job."); });
    } else if (action === "job-retry" && jobId) {
      var retryRevision = jobRevisions.get(Number(jobId)) || 0;
      post("/api/jobs/" + jobId + "/retry").then(function (result) {
        if (!result.ok) log((result.data && result.data.detail) || "the job could not be retried");
        else upsertIfUnchanged(result.data, retryRevision);
      }).catch(function () { log("Could not reach the hub to retry this job."); });
    } else if (action === "queue-delete-finished") {
      // Irreversible, so it asks. The wording names what is *not* being deleted, because
      // "delete" next to a list of tracks is the sentence a user reads as "delete my music".
      if (!window.confirm("Remove every finished row from the queue?\n\nThe files stay on disk. Only the list is cleared.")) {
        return;
      }
      target.disabled = true;
      requestJson("/api/jobs/finished", { method: "DELETE" }).then(function (result) {
        if (!result.ok) {
          log((result.data && result.data.detail) || "finished rows could not be deleted");
          return;
        }
        var ids = (result.data && result.data.ids) || [];
        removeJobs(ids);
        log(
          ids.length
            ? "Removed " + ids.length + " finished row(s). The files stay on disk."
            : "There are no finished rows to remove."
        );
      }).catch(function () {
        log("Could not reach the hub to remove finished rows.");
      }).finally(function () {
        target.disabled = false;
      });
    } else if (action === "cancel-group" && target.dataset.parentUrl) {
      post("/api/jobs/cancel", {parent_url: target.dataset.parentUrl}).then(function (result) {
        if (!result.ok) log((result.data && result.data.detail) || "the group could not be cancelled");
        // The cancelled rows come back as `job` frames; no manual DOM bookkeeping.
      }).catch(function () { log("Could not reach the hub to cancel the group."); });
    } else if (action === "requeue-failed-group" && target.dataset.parentUrl) {
      post("/api/jobs/requeue", {scope: "failed", parent_url: target.dataset.parentUrl}).then(function (result) {
        if (!result.ok) log((result.data && result.data.detail) || "the group could not be re-queued");
        // The requeued rows come back as `job` frames; no manual DOM bookkeeping.
      }).catch(function () { log("Could not reach the hub to re-queue the group."); });
    } else if (action === "queue-clear-pending") {
      if (!window.confirm("Cancel and remove every queued or waiting row?\n\nDownloading tracks are left alone. The files stay on disk.")) {
        return;
      }
      target.disabled = true;
      requestJson("/api/jobs/pending", { method: "DELETE" }).then(function (result) {
        if (!result.ok) {
          log((result.data && result.data.detail) || "pending rows could not be removed");
          return;
        }
        var ids = (result.data && result.data.ids) || [];
        removeJobs(ids);
        log(
          ids.length
            ? "Removed " + ids.length + " queued/waiting row(s). Downloading tracks are untouched."
            : "There are no queued or waiting rows to remove."
        );
      }).catch(function () {
        log("Could not reach the hub to remove pending rows.");
      }).finally(function () {
        target.disabled = false;
      });
    } else if (action === "queue-toggle-finished") {
      setFinishedVisible(!finishedVisible());
    } else if (action === "queue-clear-filters") {
      clearQueueFilters();
    } else if (action === "toggle-group" && target.dataset.parentUrl) {
      toggleGroup(target.dataset.parentUrl);
    } else if (action === "queue-toggle-groups") {
      setGroupsCollapsed(collapsedGroups.size === 0);
    } else if (action === "log-latest") {
      followLog();
    } else if (action === "log-clear") {
      clearLog();
    }
  });

  // -- collapsing the finished rows -----------------------------------------
  //
  // A queue that only grows is a queue you scroll, and this one is a record of every
  // track the user has ever asked for. The rows stay in the DOM -- hiding them with
  // `display: none` rather than removing them keeps WebSocket upserts working against the
  // same nodes, so a job that finishes while the filter is on does not reappear at the
  // top of an unfiltered-looking table.
  function finishedVisible() {
    return document.body.dataset.finished === "1";
  }

  function setFinishedVisible(visible) {
    document.body.dataset.finished = visible ? "1" : "0";
    var button = document.querySelector('[data-action="queue-toggle-finished"]');
    if (button) {
      button.setAttribute("aria-pressed", visible ? "true" : "false");
      button.textContent = visible ? "Hide finished" : "Show finished";
    }
    applyQueueFilters();
  }

  function queueQuery() {
    return queueSearch ? queueSearch.value.trim().toLowerCase() : "";
  }

  function statusFilter() {
    return queueStatus ? queueStatus.value : "all";
  }

  /* One row against the three filters, and whether it matched them. `applyQueueFilters`
   * runs it over every row; a row rebuilt in place by a progress tick runs it alone (see
   * `upsertRow`), so the two can never disagree about what a filter means.
   *
   * Matching and showing are kept apart for the folded groups: a row in one matches as it
   * always did -- its header counts it and stays to be opened -- and is only kept out of
   * sight. The match is remembered on the element (`queueMatch`), which is how the
   * in-place path notices a change the header has to follow without walking the table. */
  function filterRow(row, query, status, showFinished) {
    var matchesFinished = showFinished || row.dataset.finished !== "1";
    var matchesStatus = status === "all" || row.classList.contains("status-" + status);
    var matchesSearch = !query || row.textContent.toLowerCase().indexOf(query) !== -1;
    row.hidden = !(matchesFinished && matchesStatus && matchesSearch);
    row.queueMatch = !row.hidden;
    if (row.queueMatch && collapsedGroups.has(row.dataset.parentUrl)) row.hidden = true;
    return row.queueMatch;
  }

  function applyQueueFilters() {
    var query = queueQuery();
    var status = statusFilter();
    // Read once per pass, not once per row: it is a DOM attribute read.
    var showFinished = finishedVisible();
    var total = 0;
    var matched = 0;
    var visible = 0;
    var header = null;

    // One walk in document order, so each group header learns about its own run: a header
    // stays while any row after it (up to the next header) matches the filters.
    Array.prototype.forEach.call(body.children, function (child) {
      if (child.classList.contains("group-header")) {
        header = child;
        header.hidden = true;
        return;
      }
      if (!child.dataset.jobId) return;
      total += 1;
      if (filterRow(child, query, status, showFinished)) {
        matched += 1;
        if (header) header.hidden = false;
      }
      if (!child.hidden) visible += 1;
    });

    if (queueVisibleCount) {
      var folded = matched - visible;
      queueVisibleCount.textContent = "Showing " + visible + " of " + total + " jobs" +
        (folded ? " · " + folded + " in folded groups" : "");
    }
    if (queueEmpty) queueEmpty.hidden = total !== 0;
    if (queueTableWrap) queueTableWrap.hidden = total === 0;
    if (queueNoResults) queueNoResults.hidden = total === 0 || matched !== 0;
    document.querySelectorAll("#queue-summary button[data-status]").forEach(function (button) {
      button.setAttribute("aria-pressed", button.dataset.status === status ? "true" : "false");
    });
  }

  function clearQueueFilters() {
    if (queueSearch) queueSearch.value = "";
    if (queueStatus) queueStatus.value = "all";
    setFinishedVisible(true);
    if (queueSearch) queueSearch.focus();
  }

  if (queueSearch) queueSearch.addEventListener("input", applyQueueFilters);
  if (queueStatus) {
    queueStatus.addEventListener("change", function () {
      if (FINISHED_STATUSES.indexOf(queueStatus.value) !== -1) setFinishedVisible(true);
      else applyQueueFilters();
    });
  }
  if (queueTools) queueTools.hidden = false;
  setFinishedVisible(false);

  // -- re-queueing and clearing ---------------------------------------------
  var requeueForm = document.querySelector('[data-action="queue-requeue"]');
  if (requeueForm) {
    requeueForm.addEventListener("submit", function (event) {
      event.preventDefault();
      var select = requeueForm.querySelector('[name="scope"]');
      var button = requeueForm.querySelector('button[type="submit"]');
      if (button) button.disabled = true;
      post("/api/jobs/requeue", { scope: select ? select.value : "failed" }).then(function (result) {
        if (!result.ok) {
          log((result.data && result.data.detail) || "the re-queue failed");
          return;
        }
        // Both lists are reported, because a refused row is not an error: it is a track
        // another job already holds, and saying so is the difference between "the button
        // is broken" and "one of these was already on its way".
        var requeued = result.data.requeued || [];
        var refused = result.data.refused || [];
        log(requeued.length + " job(s) re-queued.");
        if (refused.length) {
          log(refused.length + " could not be re-queued: already running as job " + refused.join(", "));
        }
        // Each re-queued row is also published on the socket; those events update the table
        // in place, and a reconnect snapshot is the recovery path if this tab is offline.
      }).catch(function () {
        log("Could not reach the hub to re-queue jobs.");
      }).finally(function () {
        if (button) button.disabled = false;
      });
    });
  }

  function reload(result) {
    if (result && !result.ok) {
      log((result.data && result.data.detail) || "the request failed");
    }
    window.location.reload();
  }

  var loginForm = document.getElementById("login-form");
  if (loginForm) {
    loginForm.addEventListener("submit", function (event) {
      event.preventDefault();
      showError("#login-error", "");
      post("/api/wrapper/login", readForm(loginForm)).then(function (result) {
        if (!result.ok) {
          showError("#login-error", result.data.detail);
          return;
        }
        if (result.data.challenge_id) {
          // The launcher polls for 60 s and then gives up, so the page says so and starts
          // counting rather than leaving the user to guess whether it is still worth typing.
          document.getElementById("twofa-form").hidden = false;
          var left = result.data.expires_in || 60;
          document.getElementById("twofa-deadline").textContent =
            "The wrapper is waiting for a code. It gives up in " + left + "s.";
        } else {
          reload(result);
        }
      });
    });
  }

  var twofaForm = document.getElementById("twofa-form");
  if (twofaForm) {
    twofaForm.addEventListener("submit", function (event) {
      event.preventDefault();
      showError("#login-error", "");
      post("/api/wrapper/login/2fa", readForm(twofaForm)).then(function (result) {
        if (!result.ok) {
          showError("#login-error", result.data.detail);
          return;
        }
        reload(result);
      });
    });
  }

  /* -- wrapper lanes -------------------------------------------------------
   *
   * The single-wrapper card above has one login form and two endpoints, and the un-suffixed
   * pair means *lane 0*. A second lane posts to `/api/wrapper/lanes/<index>/...` instead --
   * pointing it at `/api/wrapper/login` would log lane 0 in a second time and leave the
   * other lane's account exactly as it was, which is the trap the lane card exists for.
   *
   * One delegated handler for both steps of every lane, so the flow is the existing one and
   * not a copy of it: `post`, `readForm`, `showError` and `reload` are the same helpers the
   * card above uses. What differs is only the URL, built from the `data-lane-index` the
   * template puts on the form, and the `0`/`1` sent with it: the login step answers with a
   * challenge (the 2FA form is revealed and its deadline filled in) or with a finished
   * restart (reload).
   *
   * `reload` is what "refresh the lanes list" means: the page arrives from the server with
   * every lane's state, and a client-side re-render of that card would be a second
   * implementation of it. Neither the password nor the code ever goes back into the DOM --
   * `readForm` reads and posts, and a failure shows only the hub's own `detail`.
   */
  var laneList = document.getElementById("lane-list");
  if (laneList) {
    laneList.addEventListener("submit", function (event) {
      var form = event.target.closest("form[data-lane-index]");
      if (!form) return;
      event.preventDefault();
      var index = form.dataset.laneIndex;
      var second = form.hasAttribute("data-lane-2fa");
      showError("#lane-" + index + "-error", "");
      post(
        "/api/wrapper/lanes/" + index + (second ? "/login/2fa" : "/login"),
        readForm(form)
      ).then(function (result) {
        if (!result.ok) {
          showError("#lane-" + index + "-error", result.data.detail);
          return;
        }
        if (!second && result.data.challenge_id) {
          // The launcher polls the code for 60 s and then gives up, so the deadline is said
          // out loud rather than left for the user to guess. Same wording as the card above.
          var panel = laneList.querySelector(
            'form[data-lane-2fa][data-lane-index="' + index + '"]'
          );
          if (panel) panel.hidden = false;
          var deadline = laneList.querySelector(
            '.lane[data-lane-index="' + index + '"] .lane-deadline'
          );
          if (deadline) {
            var left = result.data.expires_in || 60;
            deadline.textContent =
              "The wrapper is waiting for a code. It gives up in " + left + "s.";
          }
          return;
        }
        reload(result);
      }).catch(function () {
        showError(
          "#lane-" + index + "-error",
          "Could not reach the hub to log in to lane " + index + "."
        );
      });
    });
  }

  var enqueue = document.getElementById("enqueue");
  if (enqueue) {
    /* The form remembers itself. One operator typing the same codec every session should
     * not re-pick it, and `localStorage` is the only storage that survives a reload of a
     * page this hub does not own the server state of. Both directions are wrapped: a
     * private-mode or full store means the form starts empty, which is what it did before.
     */
    var ENQUEUE_MEMORY = "amd-hub.enqueue";
    var remembered = (function () {
      try {
        return JSON.parse(localStorage.getItem(ENQUEUE_MEMORY)) || {};
      } catch (err) {
        return {};
      }
    })();
    var codecSelect = enqueue.querySelector('[name="codec"]');
    var languageBox = enqueue.querySelector('[name="language"]');
    var forceBox = enqueue.querySelector('[name="force"]');
    var enqueueButton = enqueue.querySelector('button[type="submit"]');
    var enqueueFeedback = document.getElementById("enqueue-feedback");

    function setEnqueueFeedback(text) {
      if (!enqueueFeedback) return;
      enqueueFeedback.textContent = text || "";
      enqueueFeedback.hidden = !text;
    }
    if (
      remembered.codec &&
      codecSelect &&
      codecSelect.querySelector('option[value="' + remembered.codec + '"]')
    ) {
      codecSelect.value = remembered.codec;
    }
    if (typeof remembered.language === "string" && languageBox) languageBox.value = remembered.language;
    if (remembered.force && forceBox) forceBox.checked = true;

    /* What the form is about to send, said before it is sent. A line pasted twice is sent
     * once: every URL is a catalogue walk on the hub's side -- an artist is one request per
     * album it ever released -- and the second walk could only fold into the first. A line
     * that does not look like an Apple Music link is pointed out rather than refused; the
     * hub is what decides, and it says why per link. */
    var urlsBox = enqueue.querySelector('[name="urls"]');
    var urlsCount = document.getElementById("urls-count");
    var APPLE_LINK = /^https:\/\/(?:[\w-]+\.)*(?:music|itunes)\.apple\.com(?:[\/?#]|$)/i;

    function linksIn(text) {
      var seen = new Set();
      var links = [];
      var repeated = 0;
      String(text || "").split("\n").forEach(function (line) {
        var link = line.trim();
        if (!link) return;
        if (seen.has(link)) {
          repeated += 1;
          return;
        }
        seen.add(link);
        links.push(link);
      });
      return { links: links, repeated: repeated };
    }

    function renderLinkCount() {
      if (!urlsCount || !urlsBox) return;
      var found = linksIn(urlsBox.value);
      var odd = found.links.filter(function (link) { return !APPLE_LINK.test(link); }).length;
      var parts = [];
      if (found.links.length) parts.push(found.links.length + (found.links.length === 1 ? " link" : " links"));
      if (found.repeated) parts.push(found.repeated + " repeated, sent once");
      if (odd) parts.push(odd + (odd === 1 ? " does" : " do") + " not look like Apple Music");
      urlsCount.textContent = parts.join(" · ");
      urlsCount.classList.toggle("warn", odd > 0);
    }
    if (urlsBox) urlsBox.addEventListener("input", renderLinkCount);

    /* **A long paste is not one request.** Each expansion is at least one Apple API
     * round-trip (an artist is several), and the server now bounds them five at a time -- but
     * a single request for 337 URLs is still minutes of wall clock, which is longer than a
     * browser or a proxy will wait. That is the "Could not reach the hub" the operator saw
     * while the server was still working, and an unhandled catalogue error in one URL turned
     * the whole request into a 500. Chunks keep each request short, show progress, and let a
     * failure put back exactly the links that were not attempted.
     */
    var ENQUEUE_CHUNK = 8;

    enqueue.addEventListener("submit", function (event) {
      event.preventDefault();
      showError("#enqueue-error", "");
      var fields = readForm(enqueue);
      var urls = linksIn(fields.urls).links;
      var totals = {
        created: [],
        deduplicated: [],
        skipped: [],
        rejected: [],
        problems: [],
      };
      var attempted = 0;
      if (enqueueButton) {
        enqueueButton.disabled = true;
        enqueueButton.textContent = "Adding...";
      }
      setEnqueueFeedback(
        urls.length ? "Adding " + urls.length + " link(s)..." : "Adding your links..."
      );

      function addChunk() {
        if (attempted >= urls.length) return Promise.resolve();
        var chunk = urls.slice(attempted, attempted + ENQUEUE_CHUNK);
        setEnqueueFeedback(
          "Adding " + Math.min(attempted + ENQUEUE_CHUNK, urls.length) + "/" +
            urls.length + "..."
        );
        return post("/api/jobs", {
          urls: chunk,
          codec: fields.codec,
          language: fields.language || "",
          force: fields.force === "1",
        }).then(function (result) {
          var data = result.data || {};
          ["created", "deduplicated", "skipped", "rejected", "problems"].forEach(
            function (key) {
              (data[key] || []).forEach(function (item) { totals[key].push(item); });
            }
          );
          // A 4xx with no per-URL problems is about the request itself (an unknown codec,
          // a client that never started): every remaining chunk would say the same thing,
          // so stop and leave them in the form.
          if (!result.ok && !(data.problems && data.problems.length)) {
            var refusal = new Error(data.detail || "The links could not be added.");
            refusal.refusal = true;
            throw refusal;
          }
          attempted += chunk.length;
          return addChunk();
        });
      }

      addNext();
      function addNext() {
        return addChunk().then(function () {
          var problems = totals.problems;
          if (problems.length) {
            // Only the refused links go back into the form: the ones that queued must not be
            // re-submitted, and the old single-request handler left *everything* there.
            enqueue.querySelector('[name="urls"]').value = problems
              .map(function (problem) { return problem.url; })
              .join("\n");
            renderLinkCount();
            showError(
              "#enqueue-error",
              problems
                .map(function (problem) { return problem.url + ": " + problem.detail; })
                .join("\n")
            );
          } else {
            enqueue.querySelector('[name="urls"]').value = "";
            renderLinkCount();
          }
          try {
            localStorage.setItem(
              ENQUEUE_MEMORY,
              JSON.stringify({
                codec: fields.codec,
                language: fields.language || "",
                force: fields.force === "1",
              })
            );
          } catch (err) {
            /* The submit still worked. A refused store costs the next visit one click. */
          }
          (totals.rejected || []).forEach(function (name) {
            log("not queued: " + name);
          });
          var summary = [];
          if (totals.created.length) summary.push("Added " + totals.created.length + " job(s)");
          if (totals.deduplicated.length) {
            summary.push(totals.deduplicated.length + " already queued");
          }
          if (totals.skipped.length) summary.push(totals.skipped.length + " skipped");
          if (totals.problems.length) {
            summary.push(totals.problems.length + " link(s) need attention above");
          }
          if (!summary.length) summary.push("No new jobs were added");
          return hydrateJobs(totals.created.slice(0, 300)).then(function () {
            setEnqueueFeedback(
              summary.join(" · ") + ". The queue below is up to date."
            );
            if (queueEmpty && jobs.size === 0) applyQueueFilters();
          });
        }).catch(function (error) {
          // Whatever has not been attempted yet goes back into the form. `attempted` is the
          // number this tab has actually had answered, so a chunk that failed mid-flight is
          // included and a chunk that succeeded is not.
          var remaining = urls.slice(attempted);
          enqueue.querySelector('[name="urls"]').value = remaining.join("\n");
          renderLinkCount();
          showError(
            "#enqueue-error",
            (error && error.refusal
              ? error.message
              : "Could not reach the hub.") +
              " " +
              remaining.length +
              " link(s) are still in the form."
          );
          setEnqueueFeedback(
            totals.created.length
              ? "Added " + totals.created.length + " job(s) before the interruption."
              : ""
          );
        }).finally(function () {
          if (enqueueButton) {
            enqueueButton.disabled = false;
            enqueueButton.textContent = "Add to queue";
          }
        });
      }
    });
  }
})();
