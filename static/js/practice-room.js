'use strict';

// AI Group Practice Room — /practice
//
// Implements the two-phase state machine (answering → teach_back → completed)
// with a server-synced countdown timer, blind peer submission chips, the
// revealed AI evaluation card, and the strict 1-trial teach-back composer.
//
// Pure helpers are exported for Node regression tests (practice-room.test.cjs).
// The browser entry point runs only when the #practice-app element exists.

/* --- Pure helpers (exported for Node tests) ------------------------------ */

// practiceReadSSE parses a raw SSE buffer and invokes `receive(event, data)`
// for each complete frame. Returns the unconsumed remainder.
function practiceReadSSE(buffer, receive) {
  buffer = buffer.replace(/\r\n/g, '\n');
  let end;
  while ((end = buffer.indexOf('\n\n')) !== -1) {
    const frame = buffer.slice(0, end);
    buffer = buffer.slice(end + 2);
    if (frame.length > 131072) throw new Error('Practice update too large');
    let event = 'message';
    const data = [];
    for (const line of frame.split('\n')) {
      if (line.startsWith('event:')) event = line.slice(6).trim();
      if (line.startsWith('data:')) data.push(line.slice(5).replace(/^ /, ''));
    }
    if (data.length) receive(event, JSON.parse(data.join('\n')));
  }
  if (buffer.length > 131072) throw new Error('Practice update too large');
  return buffer;
}

// practiceFormatSeconds converts a number of seconds to "MM:SS" display.
function practiceFormatSeconds(totalSeconds) {
  const s = Math.max(0, Math.floor(totalSeconds));
  const m = Math.floor(s / 60);
  const sec = s % 60;
  return String(m).padStart(2, '0') + ':' + String(sec).padStart(2, '0');
}

// practiceSecondsRemaining computes the remaining seconds given a server
// deadline (ISO timestamp) and the server's clock at the time the deadline
// was set. `nowMs` is performance.now() relative to page load; `serverNowMs`
// is the server clock at the start of the anchor.
function practiceSecondsRemaining(deadlineIso, serverClockMs, nowMs) {
  const deadlineMs = Date.parse(deadlineIso);
  const elapsed = nowMs - serverClockMs;
  const remaining = deadlineMs - serverClockMs - elapsed;
  return Math.max(0, Math.ceil(remaining / 1000));
}

// practicePeerChipLabel produces the visible text for a peer submission chip.
// `submitted` true = blind "waiting" state; false = not yet submitted.
function practicePeerChipLabel(displayName, submitted, isSelf) {
  const suffix = isSelf ? ' (you)' : '';
  if (submitted) return displayName + suffix + ' — submitted';
  return displayName + suffix + ' — waiting';
}

// practicePhaseLabel returns the human-readable phase label.
function practicePhaseLabel(phase) {
  if (phase === 'answering') return 'Answering';
  if (phase === 'teach_back') return 'Teach-back';
  if (phase === 'completed') return 'Completed';
  return phase;
}

// practiceVerdictBadgeClass returns the CSS class suffix for a verdict.
function practiceVerdictBadgeClass(verdict) {
  if (verdict === 'mastered') return 'mastered';
  if (verdict === 'needs_review') return 'needs_review';
  if (verdict === 'missed') return 'missed';
  return 'needs_review';
}

if (typeof module !== 'undefined' && module.exports) {
  module.exports = {
    practiceReadSSE,
    practiceFormatSeconds,
    practiceSecondsRemaining,
    practicePeerChipLabel,
    practicePhaseLabel,
    practiceVerdictBadgeClass,
  };
}

/* --- Browser entry point ------------------------------------------------ */

if (typeof document !== 'undefined' && document.getElementById('practice-app')) {
  (() => {
    const el = (id) => document.getElementById(id);
    const token = sessionToken();
    const initialScope = sessionScope();
    const checkAccount = () => {
      if (sessionScope() !== initialScope) {
        stopStream();
        window.location.reload();
        throw Error('Your account changed. Reload this page.');
      }
    };

    let group = null;          // current group object from API
    let currentRound = null;   // current round from API
    let submissions = [];      // current round's submissions
    let progressLog = [];      // group's progress log
    let evaluation = null;     // revealed evaluation (teach_back phase)
    let myTeachBackSubmitted = false;
    let stream = null;         // AbortController for SSE stream
    let streamGeneration = 0;
    let timerAnchor = null;     // { serverClockMs, deadlineIso }
    let timerInterval = null;
    let busy = false;
    let disposed = false;
    let myId = 0;

    const auth = () => ({ Authorization: 'Bearer ' + token });

    function setStatus(text, type = '') {
      const statusEl = el('practice-status');
      if (!statusEl) return;
      statusEl.textContent = text;
      statusEl.className = 'practice-status' + (type ? ' ' + type : '');
    }

    function setBusy(value) {
      busy = value;
      for (const id of [
        'practice-submit-btn',
        'practice-teachback-submit',
        'practice-create-submit',
        'practice-join-btn',
        'practice-copy-code',
        'practice-leave-btn',
        'practice-complete-btn',
      ]) {
        const target = el(id);
        if (target) target.disabled = value;
      }
    }

    async function api(path, method = 'GET', body) {
      checkAccount();
      const options = { method, credentials: 'same-origin', headers: auth(), cache: 'no-store' };
      if (body !== undefined) {
        options.headers['Content-Type'] = 'application/json';
        options.body = JSON.stringify(body);
      }
      const response = await fetch('/api/v1/practice/' + path, options);
      checkAccount();
      if (response.status === 204) return null;
      let value;
      try {
        value = await response.json();
      } catch (_) {
        throw new Error('Could not load the practice room. Please try again.');
      }
      checkAccount();
      if (!response.ok) {
        const error = new Error(value.error || 'Could not load the practice room.');
        error.status = response.status;
        throw error;
      }
      return value;
    }

    /* --- Lobby rendering ------------------------------------------------- */

    async function refreshLobby() {
      if (disposed || group) return;
      try {
        const data = await api('groups');
        if (disposed || group) return;
        const list = el('practice-groups');
        list.replaceChildren();
        const groups = data.groups || [];
        if (!groups.length) {
          const empty = document.createElement('li');
          empty.className = 'practice-muted';
          empty.textContent = 'No groups yet. Create one or join with an invite code.';
          list.append(empty);
        }
        for (const g of groups) {
          const item = document.createElement('li');
          item.className = 'practice-group-item';
          const text = document.createElement('div');
          const title = document.createElement('strong');
          title.textContent = g.title || ('Group ' + g.id);
          const detail = document.createElement('p');
          const memberCount = g.member_count || g.members?.length || 0;
          detail.textContent = memberCount + ' member' + (memberCount === 1 ? '' : 's') +
            ' · ' + (g.status === 'active' ? 'in session' : g.status === 'completed' ? 'completed' : 'idle');
          text.append(title, detail);
          const meta = document.createElement('span');
          meta.className = 'practice-group-meta';
          meta.textContent = 'ID ' + g.id;
          const button = document.createElement('button');
          button.type = 'button';
          button.className = 'practice-btn secondary';
          button.textContent = 'Open';
          button.addEventListener('click', () => enterGroup(g.id));
          item.append(text, meta, button);
          list.append(item);
        }
        setStatus('Choose a group to open, or create / join one above.');
      } catch (error) {
        setStatus(error.message, 'error');
      }
    }

    /* --- Create group ----------------------------------------------------- */

    async function createGroup() {
      if (busy) return;
      const title = el('practice-create-title')?.value.trim();
      const domainMode = el('practice-domain-mode')?.value || 'cycle';
      const answerSecs = parseInt(el('practice-answer-seconds')?.value, 10) || 120;
      const teachbackSecs = parseInt(el('practice-teachback-seconds')?.value, 10) || 90;
      if (!title || title.length < 3) {
        setStatus('Give your group a title (at least 3 characters).', 'error');
        el('practice-create-title')?.focus();
        return;
      }
      setBusy(true);
      try {
        const result = await api('groups', 'POST', {
          title,
          domain_mode: domainMode,
          answer_seconds: answerSecs,
          teachback_seconds: teachbackSecs,
        });
        group = result.group;
        enterGroup(group.id);
      } catch (error) {
        setStatus(error.message, 'error');
      } finally {
        setBusy(false);
      }
    }

    /* --- Join by invite code --------------------------------------------- */

    async function joinGroup() {
      if (busy) return;
      const code = el('practice-join-code')?.value.trim().toUpperCase();
      if (!code) {
        setStatus('Enter an invite code to join.', 'error');
        el('practice-join-code')?.focus();
        return;
      }
      setBusy(true);
      try {
        const result = await api('groups/join', 'POST', { code });
        group = result.group;
        enterGroup(group.id);
      } catch (error) {
        if (error.status === 409) {
          setStatus('That group is already full (5 members max).', 'error');
        } else {
          setStatus(error.message, 'error');
        }
      } finally {
        setBusy(false);
      }
    }

    /* --- Copy invite code ------------------------------------------------- */

    function copyInviteCode() {
      if (!group) return;
      navigator.clipboard.writeText(group.invite_code || '').then(() => {
        setStatus('Invite code copied. Share it with 1–4 more learners to start.', 'success');
      }).catch(() => {
        const codeEl = el('practice-invite-code');
        if (codeEl) {
          codeEl.select();
          document.execCommand('copy');
          setStatus('Invite code selected. Press Ctrl+C to copy.', 'success');
        }
      });
    }

    /* --- Enter a group ---------------------------------------------------- */

    async function enterGroup(id) {
      if (busy) return;
      setBusy(true);
      try {
        const data = await api('groups/' + id);
        group = data.group;
        currentRound = data.current_round;
        submissions = data.submissions || [];
        progressLog = data.progress_log || [];
        evaluation = null;
        myTeachBackSubmitted = false;
        showSession();
        startStream(group.id);
        setStatus('You are in. ' + (currentRound ? 'Waiting for the host to start the session.' : 'Host can start the session when 2+ members are present.'));
      } catch (error) {
        setStatus(error.message, 'error');
      } finally {
        setBusy(false);
      }
    }

    /* --- Session rendering ------------------------------------------------ */

    function showSession() {
      el('practice-lobby').hidden = true;
      el('practice-session').classList.add('visible');
      renderSession();
    }

    function hideSession() {
      stopStream();
      group = null;
      currentRound = null;
      submissions = [];
      progressLog = [];
      evaluation = null;
      myTeachBackSubmitted = false;
      timerAnchor = null;
      if (timerInterval) { clearInterval(timerInterval); timerInterval = null; }
      el('practice-session').classList.remove('visible');
      el('practice-lobby').hidden = false;
    }

    function renderSession() {
      if (!group) return;
      el('practice-session-title').textContent = group.title || 'Practice group';
      el('practice-group-id').textContent = '#' + group.id;

      // Members
      const membersEl = el('practice-members');
      membersEl.replaceChildren();
      for (const m of (group.members || [])) {
        const chip = document.createElement('span');
        chip.className = 'practice-peer-chip' + (m.submitted ? ' submitted' : '');
        const dot = document.createElement('span');
        dot.className = 'chip-dot';
        const label = document.createElement('span');
        label.textContent = m.display_name + (m.user_id === myId ? ' (you)' : '');
        chip.append(dot, label);
        membersEl.append(chip);
      }

      // Current round
      if (currentRound) {
        el('practice-round-section').hidden = false;
        el('practice-domain-badge').textContent = currentRound.domain || '';
        el('practice-question').textContent = currentRound.question || '';
        el('practice-phase-label').textContent = practicePhaseLabel(currentRound.phase);
        el('practice-phase-label').hidden = false;

        // Peer chips (blind during answering)
        renderPeerChips();

        // Thought editor — only during answering phase
        const thoughtEditor = el('practice-thought-editor');
        if (currentRound.phase === 'answering') {
          thoughtEditor.hidden = false;
          el('practice-thought-input').disabled = false;
          el('practice-submit-btn').disabled = false;
        } else {
          thoughtEditor.hidden = true;
          el('practice-thought-input').disabled = true;
          el('practice-submit-btn').disabled = true;
        }

        // Evaluation card — only during teach_back or completed
        const evalCard = el('practice-eval-card');
        if (evaluation && (currentRound.phase === 'teach_back' || currentRound.phase === 'completed')) {
          evalCard.hidden = false;
          renderEvaluation();
        } else {
          evalCard.hidden = true;
        }

        // Peer answers — revealed during teach_back
        const peerAnswers = el('practice-peer-answers');
        if (currentRound.phase === 'teach_back' || currentRound.phase === 'completed') {
          peerAnswers.hidden = false;
          renderPeerAnswers();
        } else {
          peerAnswers.hidden = true;
          peerAnswers.replaceChildren();
        }

        // Teach-back composer — only during teach_back phase, 1 trial
        const teachback = el('practice-teachback');
        if (currentRound.phase === 'teach_back') {
          teachback.hidden = false;
          if (myTeachBackSubmitted) {
            teachback.classList.add('locked');
            el('practice-teachback-lock-notice').className = 'lock-notice done';
            el('practice-teachback-lock-notice').textContent = 'Teach-back submitted. Waiting for the next round.';
            el('practice-teachback-input').disabled = true;
            el('practice-teachback-submit').disabled = true;
          } else {
            teachback.classList.remove('locked');
            el('practice-teachback-lock-notice').className = 'lock-notice';
            el('practice-teachback-lock-notice').textContent = 'You get exactly one trial. Read carefully before submitting.';
            el('practice-teachback-input').disabled = false;
            el('practice-teachback-submit').disabled = false;
          }
        } else {
          teachback.hidden = true;
          teachback.classList.remove('locked');
        }

        // Timer
        renderTimer();
      } else {
        el('practice-round-section').hidden = true;
      }

      // Progress log
      renderProgressLog();

      // Connection status
      el('practice-connection').textContent = stream ? 'Live · Connected to the practice room' : 'Disconnected';
      el('practice-connection').classList.toggle('live', !!stream);
    }

    function renderPeerChips() {
      const chipsEl = el('practice-peer-chips');
      chipsEl.replaceChildren();
      for (const m of (group.members || [])) {
        const chip = document.createElement('span');
        chip.className = 'practice-peer-chip' + (m.submitted ? ' submitted' : '');
        const dot = document.createElement('span');
        dot.className = 'chip-dot';
        const label = document.createElement('span');
        label.textContent = practicePeerChipLabel(m.display_name, m.submitted, m.user_id === myId);
        chip.append(dot, label);
        chipsEl.append(chip);
      }
    }

    function renderEvaluation() {
      const card = el('practice-eval-card');
      card.replaceChildren();
      const h3 = document.createElement('h3');
      h3.textContent = 'AI Evaluation';
      card.append(h3);

      if (evaluation.winner_confirm) {
        addEvalSection(card, 'Who got it right', evaluation.winner_confirm);
      }
      if (evaluation.corrections) {
        addEvalSection(card, 'Corrections', evaluation.corrections);
      }
      if (evaluation.trade_off) {
        addEvalSection(card, 'Production trade-off', evaluation.trade_off);
      }

      // Per-member verdicts
      const verdictsEl = document.createElement('div');
      verdictsEl.className = 'practice-eval-section';
      const verdictsLabel = document.createElement('strong');
      verdictsLabel.textContent = 'Member verdicts';
      verdictsEl.append(verdictsLabel);
      for (const mv of (evaluation.member_verdicts || [])) {
        const row = document.createElement('div');
        row.className = 'verdict-row';
        const name = document.createElement('span');
        const member = (group.members || []).find((m) => m.user_id === mv.member_id || m.user_id === mv.user_id);
        name.textContent = member ? member.display_name : ('Member ' + (mv.member_id || mv.user_id));
        const badge = document.createElement('span');
        badge.className = 'verdict-badge ' + practiceVerdictBadgeClass(mv.verdict);
        badge.textContent = mv.verdict;
        row.append(name, badge);
        verdictsEl.append(row);
      }
      card.append(verdictsEl);
    }

    function addEvalSection(card, label, text) {
      const section = document.createElement('div');
      section.className = 'practice-eval-section';
      const strong = document.createElement('strong');
      strong.textContent = label;
      const p = document.createElement('p');
      p.textContent = text;
      section.append(strong, p);
      card.append(section);
    }

    function renderPeerAnswers() {
      const container = el('practice-peer-answers');
      container.replaceChildren();
      for (const sub of submissions) {
        if (sub.phase !== 'initial') continue;
        const member = (group.members || []).find((m) => m.user_id === sub.user_id);
        const card = document.createElement('div');
        card.className = 'practice-peer-answer';
        const name = document.createElement('strong');
        name.textContent = member ? member.display_name : ('Member ' + sub.user_id);
        const badge = document.createElement('span');
        badge.className = 'verdict-badge ' + practiceVerdictBadgeClass(sub.verdict || 'needs_review');
        badge.textContent = sub.verdict || 'pending';
        const text = document.createElement('p');
        text.textContent = sub.response_text || '(no answer submitted)';
        card.append(name, badge, text);
        container.append(card);
      }
    }

    function renderTimer() {
      if (!currentRound || !currentRound.deadline_at) return;
      const timerEl = el('practice-timer');
      const progressEl = el('practice-timer-progress-bar');
      if (!timerEl) return;

      // Compute remaining seconds on first render; update on interval.
      if (!timerAnchor || timerAnchor.deadlineIso !== currentRound.deadline_at) {
        timerAnchor = {
          serverClockMs: currentRound.started_at ? Date.parse(currentRound.started_at) : Date.now(),
          deadlineIso: currentRound.deadline_at,
        };
      }
      updateTimerDisplay();

      // Start interval if not already running
      if (!timerInterval) {
        timerInterval = setInterval(updateTimerDisplay, 1000);
      }
    }

    function updateTimerDisplay() {
      if (!timerAnchor || !currentRound) return;
      const seconds = practiceSecondsRemaining(
        timerAnchor.deadlineIso,
        timerAnchor.serverClockMs,
        Date.now()
      );
      const timerEl = el('practice-timer');
      const progressEl = el('practice-timer-progress-bar');
      if (timerEl) {
        timerEl.textContent = practiceFormatSeconds(seconds);
        timerEl.classList.toggle('warning', seconds <= 10);
      }
      if (progressEl) {
        const total = currentRound.phase === 'teach_back'
          ? (group.teachback_seconds || 90)
          : (group.answer_seconds || 120);
        const pct = total > 0 ? Math.max(0, 100 - (seconds / total) * 100) : 100;
        progressEl.style.width = pct + '%';
        progressEl.classList.toggle('warning', seconds <= 10);
      }
    }

    function renderProgressLog() {
      const container = el('practice-progress-list');
      container.replaceChildren();
      if (!progressLog || !progressLog.length) {
        container.append(Object.assign(document.createElement('li'), {
          textContent: 'No progress yet. Complete a round to build the log.',
        }));
        return;
      }
      for (const entry of progressLog) {
        const li = document.createElement('li');
        const domain = document.createElement('span');
        domain.className = 'practice-progress-domain';
        domain.textContent = entry.domain || 'General';
        const status = document.createElement('span');
        status.className = 'practice-progress-status ' + (entry.status || 'needs_review');
        status.textContent = entry.status === 'mastered' ? 'Mastered' : entry.status === 'missed' ? 'Missed' : 'Needs review';
        li.append(domain, status);
        container.append(li);
      }
    }

    /* --- SSE stream with polling fallback -------------------------------- */

    function stopStream() {
      streamGeneration++;
      if (stream) { stream.abort(); stream = null; }
    }

    async function startStream(groupId) {
      stopStream();
      const currentGen = streamGeneration;
      stream = new AbortController();
      const signal = stream.signal;
      let backoff = 2000;
      let pollInterval = null;

      async function connect() {
        while (!disposed && !signal.aborted && currentGen === streamGeneration && group) {
          try {
            const response = await fetch('/api/v1/practice/groups/' + groupId + '/stream', {
              headers: auth(),
              credentials: 'same-origin',
              cache: 'no-store',
              signal,
            });
            if ([401, 403, 404].includes(response.status)) {
              hideSession();
              setStatus('Your group membership ended. Return to the lobby.', 'error');
              refreshLobby();
              return;
            }
            if (!response.ok || !response.body || !response.headers.get('content-type')?.includes('text/event-stream')) {
              throw new Error('Stream connection failed');
            }
            el('practice-connection').textContent = 'Live · Connected to the practice room';
            el('practice-connection').classList.add('live');
            backoff = 2000;

            const reader = response.body.getReader();
            const decoder = new TextDecoder();
            let buffer = '';
            while (!signal.aborted && currentGen === streamGeneration) {
              const { value, done } = await reader.read();
              if (done) break;
              buffer = practiceReadSSE(buffer + decoder.decode(value, { stream: true }), (event, data) => {
                if (currentGen !== streamGeneration) return;
                handleSSEEvent(event, data);
              });
            }
            try { await reader.cancel(); } catch (_) { /* already aborted */ }
          } catch (_) {
            if (signal.aborted || currentGen !== streamGeneration) return;
          }
          if (signal.aborted || currentGen !== streamGeneration || disposed) return;
          el('practice-connection').textContent = 'Reconnecting… Timer may be out of date.';
          el('practice-connection').classList.remove('live');
          // Polling fallback while the stream is down
          if (!pollInterval) {
            pollInterval = setInterval(() => {
              if (disposed || currentGen !== streamGeneration) {
                clearInterval(pollInterval);
                pollInterval = null;
                return;
              }
              refreshGroupState().catch(() => {});
            }, 5000);
          }
          await new Promise((resolve) => {
            const t = setTimeout(resolve, backoff);
            signal.addEventListener('abort', () => clearTimeout(t), { once: true });
          });
          backoff = Math.min(15000, backoff * 2);
        }
      }

      connect();
    }

    function handleSSEEvent(event, data) {
      checkAccount();
      switch (event) {
        case 'snapshot':
          group = data.group || group;
          currentRound = data.current_round || currentRound;
          submissions = data.submissions || submissions;
          progressLog = data.progress_log || progressLog;
          evaluation = data.evaluation || null;
          timerAnchor = null; // force timer re-anchor
          renderSession();
          break;
        case 'member_joined':
          if (data.group) group = data.group;
          renderPeerChips();
          el('practice-members').replaceChildren();
          for (const m of (group.members || [])) {
            const chip = document.createElement('span');
            chip.className = 'practice-peer-chip';
            const label = document.createElement('span');
            label.textContent = m.display_name + (m.user_id === myId ? ' (you)' : '');
            chip.append(label);
            el('practice-members').append(chip);
          }
          break;
        case 'submission_received':
          if (Array.isArray(data.submissions)) submissions = data.submissions;
          renderPeerChips();
          if (currentRound?.phase === 'teach_back') {
            renderPeerAnswers();
          }
          break;
        case 'phase_changed':
          if (data.current_round) currentRound = data.current_round;
          if (data.evaluation !== undefined) evaluation = data.evaluation;
          timerAnchor = null;
          renderSession();
          break;
        case 'round_pivoted':
          if (data.current_round) currentRound = data.current_round;
          if (Array.isArray(data.submissions)) submissions = data.submissions;
          if (Array.isArray(data.progress_log)) progressLog = data.progress_log;
          evaluation = null;
          myTeachBackSubmitted = false;
          timerAnchor = null;
          renderSession();
          break;
        case 'session_completed':
          if (data.progress_log) progressLog = data.progress_log;
          if (data.current_round) currentRound = data.current_round;
          renderSession();
          setStatus('Session complete. Well done! The host can start a new session or end the room.');
          break;
        case 'heartbeat':
          break;
        default:
          break;
      }
    }

    async function refreshGroupState() {
      if (!group) return;
      try {
        const data = await api('groups/' + group.id);
        group = data.group;
        currentRound = data.current_round;
        submissions = data.submissions || [];
        progressLog = data.progress_log || [];
        renderSession();
      } catch (_) {
        /* silent — polling fallback */
      }
    }

    /* --- Submit initial thought path -------------------------------------- */

    async function submitThought() {
      if (busy || !currentRound || currentRound.phase !== 'answering') return;
      const text = el('practice-thought-input').value.trim();
      if (!text) {
        setStatus('Write your thought path before submitting.', 'error');
        el('practice-thought-input').focus();
        return;
      }
      setBusy(true);
      try {
        await api(
          'groups/' + group.id + '/rounds/' + currentRound.id + '/submit',
          'POST',
          { phase: 'initial', response_text: text }
        );
        el('practice-thought-input').value = '';
        setStatus('Thought path submitted. Waiting for other members…', 'success');
      } catch (error) {
        if (error.status === 409) {
          setStatus('You already submitted for this round.', 'error');
        } else {
          setStatus(error.message, 'error');
        }
      } finally {
        setBusy(false);
      }
    }

    /* --- Submit teach-back (1 trial) -------------------------------------- */

    async function submitTeachBack() {
      if (busy || !currentRound || currentRound.phase !== 'teach_back') return;
      if (myTeachBackSubmitted) return;
      const text = el('practice-teachback-input').value.trim();
      if (!text) {
        setStatus('Write your teach-back before submitting.', 'error');
        el('practice-teachback-input').focus();
        return;
      }
      setBusy(true);
      try {
        await api(
          'groups/' + group.id + '/rounds/' + currentRound.id + '/submit',
          'POST',
          { phase: 'teach_back', response_text: text }
        );
        myTeachBackSubmitted = true;
        el('practice-teachback-input').value = '';
        renderSession();
        setStatus('Teach-back submitted. One trial used — waiting for the next round.', 'success');
      } catch (error) {
        if (error.status === 409) {
          myTeachBackSubmitted = true;
          renderSession();
          setStatus('Teach-back already submitted for this round.', 'error');
        } else {
          setStatus(error.message, 'error');
        }
      } finally {
        setBusy(false);
      }
    }

    /* --- Host actions ----------------------------------------------------- */

    async function startSession() {
      if (busy || !group) return;
      setBusy(true);
      try {
        const data = await api('groups/' + group.id + '/start', 'POST', {});
        currentRound = data.current_round || null;
        submissions = data.submissions || [];
        myTeachBackSubmitted = false;
        timerAnchor = null;
        renderSession();
        setStatus('Session started. The question is now live.');
      } catch (error) {
        if (error.status === 409) {
          setStatus('A session is already in progress.', 'error');
        } else if (error.status === 400) {
          setStatus('Need at least 2 members to start.', 'error');
        } else {
          setStatus(error.message, 'error');
        }
      } finally {
        setBusy(false);
      }
    }

    async function advancePhase() {
      if (busy || !group) return;
      setBusy(true);
      try {
        const data = await api('groups/' + group.id + '/advance', 'POST', {});
        currentRound = data.current_round || currentRound;
        submissions = data.submissions || submissions;
        evaluation = data.evaluation || evaluation;
        timerAnchor = null;
        renderSession();
        setStatus('Phase advanced.');
      } catch (error) {
        setStatus(error.message, 'error');
      } finally {
        setBusy(false);
      }
    }

    async function completeSession() {
      if (busy || !group) return;
      setBusy(true);
      try {
        await api('groups/' + group.id + '/complete', 'POST', {});
        hideSession();
        setStatus('Session completed. Thank you for practicing!', 'success');
        refreshLobby();
      } catch (error) {
        setStatus(error.message, 'error');
      } finally {
        setBusy(false);
      }
    }

    async function leaveGroup() {
      if (busy || !group) return;
      setBusy(true);
      try {
        await api('groups/' + group.id + '/membership', 'DELETE');
        hideSession();
        setStatus('You left the group.', 'success');
        refreshLobby();
      } catch (error) {
        setStatus(error.message, 'error');
      } finally {
        setBusy(false);
      }
    }

    /* --- Event wiring ------------------------------------------------------ */

    el('practice-create-form')?.addEventListener('submit', (e) => {
      e.preventDefault();
      createGroup();
    });
    el('practice-join-form')?.addEventListener('submit', (e) => {
      e.preventDefault();
      joinGroup();
    });
    el('practice-copy-code')?.addEventListener('click', copyInviteCode);
    el('practice-submit-btn')?.addEventListener('click', submitThought);
    el('practice-teachback-submit')?.addEventListener('click', submitTeachBack);
    el('practice-start-btn')?.addEventListener('click', startSession);
    el('practice-advance-btn')?.addEventListener('click', advancePhase);
    el('practice-complete-btn')?.addEventListener('click', completeSession);
    el('practice-leave-btn')?.addEventListener('click', leaveGroup);
    el('practice-refresh')?.addEventListener('click', refreshLobby);

    // Theme toggle
    el('practice-theme')?.addEventListener('click', () => {
      localStorage.setItem(
        'darkMode',
        String(document.documentElement.classList.toggle('dark'))
      );
    });
    // Logout
    el('practice-logout')?.addEventListener('click', () => {
      hideSession();
      endSession(token);
    });

    // Lifecycle
    window.addEventListener('pagehide', () => {
      disposed = true;
      stopStream();
      if (timerInterval) { clearInterval(timerInterval); timerInterval = null; }
    });
    window.addEventListener('pageshow', (event) => {
      if (event.persisted) window.location.reload();
    });

    // Fetch own user ID
    fetch('/api/v1/me', { headers: auth(), cache: 'no-store' })
      .then((r) => (r.ok ? r.json() : null))
      .then((me) => {
        checkAccount();
        myId = me?.id || 0;
      })
      .catch(() => {});

    refreshLobby();
  })();
}
