'use strict';

const {
  practiceReadSSE,
  practiceFormatSeconds,
  practiceSecondsRemaining,
  practicePeerChipLabel,
  practicePhaseLabel,
  practiceVerdictBadgeClass,
} = require('./practice-room.js');

const assert = require('node:assert');
const { test } = require('node:test');

/* --- practiceFormatSeconds ------------------------------------------------ */

test('practiceFormatSeconds formats 0 as 00:00', () => {
  assert.strictEqual(practiceFormatSeconds(0), '00:00');
});

test('practiceFormatSeconds formats 59 as 00:59', () => {
  assert.strictEqual(practiceFormatSeconds(59), '00:59');
});

test('practiceFormatSeconds formats 60 as 01:00', () => {
  assert.strictEqual(practiceFormatSeconds(60), '01:00');
});

test('practiceFormatSeconds formats 3600 as 01:00:00 → no, just 60:00', () => {
  assert.strictEqual(practiceFormatSeconds(3600), '60:00');
});

test('practiceFormatSeconds clamps negative to 00:00', () => {
  assert.strictEqual(practiceFormatSeconds(-5), '00:00');
});

/* --- practiceSecondsRemaining --------------------------------------------- */

test('practiceSecondsRemaining computes correct remaining seconds', () => {
  const serverClockMs = 100000; // arbitrary epoch
  const deadlineIso = new Date(serverClockMs + 90 * 1000).toISOString(); // 90s later
  const nowMs = serverClockMs + 30 * 1000; // 30s elapsed
  const remaining = practiceSecondsRemaining(deadlineIso, serverClockMs, nowMs);
  assert.strictEqual(remaining, 60);
});

test('practiceSecondsRemaining clamps to 0 when past deadline', () => {
  const serverClockMs = 100000;
  const deadlineIso = new Date(serverClockMs + 10 * 1000).toISOString();
  const nowMs = serverClockMs + 999 * 1000; // way past
  const remaining = practiceSecondsRemaining(deadlineIso, serverClockMs, nowMs);
  assert.strictEqual(remaining, 0);
});

/* --- practicePeerChipLabel ------------------------------------------------ */

test('practicePeerChipLabel for submitted peer', () => {
  assert.strictEqual(
    practicePeerChipLabel('Alice', true, false),
    'Alice — submitted'
  );
});

test('practicePeerChipLabel for waiting peer', () => {
  assert.strictEqual(
    practicePeerChipLabel('Bob', false, false),
    'Bob — waiting'
  );
});

test('practicePeerChipLabel for self (you)', () => {
  assert.strictEqual(
    practicePeerChipLabel('Carol', true, true),
    'Carol (you) — submitted'
  );
});

/* --- practicePhaseLabel --------------------------------------------------- */

test('practicePhaseLabel maps all three phases', () => {
  assert.strictEqual(practicePhaseLabel('answering'), 'Answering');
  assert.strictEqual(practicePhaseLabel('teach_back'), 'Teach-back');
  assert.strictEqual(practicePhaseLabel('completed'), 'Completed');
});

test('practicePhaseLabel returns unknown phase verbatim', () => {
  assert.strictEqual(practicePhaseLabel('weird'), 'weird');
});

/* --- practiceVerdictBadgeClass ------------------------------------------- */

test('practiceVerdictBadgeClass maps all verdicts', () => {
  assert.strictEqual(practiceVerdictBadgeClass('mastered'), 'mastered');
  assert.strictEqual(practiceVerdictBadgeClass('needs_review'), 'needs_review');
  assert.strictEqual(practiceVerdictBadgeClass('missed'), 'missed');
});

test('practiceVerdictBadgeClass defaults to needs_review for unknown', () => {
  assert.strictEqual(practiceVerdictBadgeClass('unknown'), 'needs_review');
});

/* --- practiceReadSSE ------------------------------------------------------ */

test('practiceReadSSE parses a single snapshot event', () => {
  const buffer = 'event: snapshot\ndata: {"group":{"id":1}}\n\n';
  const events = [];
  const remaining = practiceReadSSE(buffer, (event, data) => {
    events.push({ event, data });
  });
  assert.strictEqual(remaining, '');
  assert.strictEqual(events.length, 1);
  assert.strictEqual(events[0].event, 'snapshot');
  assert.strictEqual(events[0].data.group.id, 1);
});

test('practiceReadSSE parses multiple events in one buffer', () => {
  const buffer =
    'event: heartbeat\ndata: {}\n\n' +
    'event: submission_received\ndata: {"submissions":[]}\n\n' +
    'event: phase_changed\ndata: {"current_round":{"phase":"teach_back"}}\n\n';
  const events = [];
  const remaining = practiceReadSSE(buffer, (event, data) => {
    events.push({ event, data });
  });
  assert.strictEqual(remaining.length, 0, 'no trailing partial frame');
  assert.strictEqual(events.length, 3);
  assert.strictEqual(events[0].event, 'heartbeat');
  assert.strictEqual(events[1].event, 'submission_received');
  assert.strictEqual(events[2].event, 'phase_changed');
  assert.strictEqual(events[2].data.current_round.phase, 'teach_back');
});

test('practiceReadSSE returns unconsumed remainder for partial frame', () => {
  const buffer = 'event: snapshot\ndata: {"group"'; // no trailing \n\n
  const events = [];
  const remaining = practiceReadSSE(buffer, (event, data) => {
    events.push(event);
  });
  assert.strictEqual(events.length, 0);
  assert.strictEqual(remaining, buffer);
});

test('practiceReadSSE rejects oversized frames', () => {
  const huge = 'event: snapshot\ndata: ' + 'x'.repeat(200000) + '\n\n';
  assert.throws(() => {
    practiceReadSSE(huge, () => {});
  }, /too large/);
});

/* --- template check ------------------------------------------------------- */

test('templates/practice.html includes practice-room.js', async () => {
  const { readFileSync } = require('node:fs');
  const { join } = require('node:path');
  const source = readFileSync(join(__dirname, '../../templates/practice.html'), 'utf8');
  assert.ok(
    source.includes('practice-room.js'),
    'templates/practice.html must reference practice-room.js'
  );
  assert.ok(
    source.includes('practice-app'),
    'templates/practice.html must contain #practice-app'
  );
});
