// 已讀的純規則（Web/readrules.js）：看過與提醒的先後、什麼時候再送一次、收到的形狀
import test from 'node:test';
import assert from 'node:assert/strict';
import { READ_SLACK_MS, readCovers, readKey, parseReads } from '../../web/readrules.js';

test('看過之前開始閃的算看過了，之後才開始的不算', () => {
  const now = 1_000_000;
  assert.equal(readCovers(0, now - 60_000, now), true, '剛剛看過');
  assert.equal(readCovers(0, now, now), true);
  assert.equal(readCovers(120_000, now - 60_000, now), false, '兩分鐘前看過、一分鐘前才閃');
  assert.equal(readCovers(60_000 + READ_SLACK_MS, now - 60_000, now), true, '差幾秒算看過（事件送達要時間）');
  assert.equal(readCovers(60_001 + READ_SLACK_MS, now - 60_000, now), false);
  assert.equal(readCovers(-1, now, now), false);
  assert.equal(readCovers(undefined, now, now), false);
});

test('同一個狀態只送一次；執行中不看更新時間', () => {
  const idle = { updatedAt: 5 };
  assert.equal(readKey(idle, 0), readKey({ updatedAt: 5 }, 0));
  assert.notEqual(readKey(idle, 0), readKey({ updatedAt: 6 }, 0), '有新的回覆');
  assert.notEqual(readKey(idle, 0), readKey(idle, 99), '又開始閃');
  assert.notEqual(readKey(idle, 0), readKey({ updatedAt: 5, unread: true }, 0));
  assert.equal(readKey({ running: true, updatedAt: 1 }, 0), readKey({ running: true, updatedAt: 2 }, 0));
  assert.notEqual(readKey({ running: true }, 0), readKey({ running: true, waiting: true }, 0), '等你回應');
  assert.equal(readKey(null, 0), readKey({}, undefined));
});

test('收到的清單：形狀不對的丟掉', () => {
  assert.deepEqual(parseReads({ reads: [{ conversationId: 'a', ageMs: 3 }, null, { conversationId: 1, ageMs: 3 }, { conversationId: 'b' }, { conversationId: 'c', ageMs: -1 }] }), [{ id: 'a', ageMs: 3 }]);
  assert.deepEqual(parseReads({}), []);
  assert.deepEqual(parseReads(null), []);
});
