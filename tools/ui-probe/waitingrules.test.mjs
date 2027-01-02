import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
const src = readFileSync(new URL('../../web/waitingrules.js', import.meta.url), 'utf8');
const { waitingItems } = await import('data:text/javascript;base64,' + Buffer.from(src).toString('base64'));
test('只跳轉仍待處理的授權、計畫與問題，保留順序', () => {
 const items = [{id:'a',kind:'Approval',status:'Done'},{id:'b',kind:'Approval',status:'Waiting'},{id:'c',kind:'Tool',status:'Waiting'},{id:'d',kind:'Question',status:'Waiting'},{id:'e',kind:'PlanApproval',status:'Waiting'}];
 assert.deepEqual(waitingItems(items.values()).map(x=>x.id), ['b','d','e']);
 items[1].status='Done'; assert.deepEqual(waitingItems(items).map(x=>x.id), ['d','e']);
 assert.deepEqual(waitingItems([]), []);
});
