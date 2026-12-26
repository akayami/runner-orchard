import assert from 'node:assert/strict';
import test from 'node:test';

import {describe} from './build-status@runner-orchard.github.io/state.js';

const now = 1_700_000_000;
const status = (accepting, ...slots) => JSON.stringify({time: now - 1, accepting, slots});
const free = {name: 'a', state: 'free', since: now - 9000};
const busy = {name: 'b', state: 'busy', since: now - 725};
const text = content => describe(content, now).text;

test('a build runs', () => {
    assert.equal(text(status(true, free, busy)), 'Building · 12 min');
    assert.equal(text(status(false, busy, free)), 'Finishing a build · 12 min');
    assert.equal(text(status(undefined, busy)), 'Building · 12 min');
    assert.equal(text(status(true, {...busy, since: now - 5})), 'Building');
    assert.equal(text(status(true, {...busy, since: null})), 'Building');
    assert.equal(text(status(true, busy, {...busy, since: now - 3700})), 'Building · 61 min');
    assert.equal(text(status(true, busy, {name: 'c', state: 'unknown'})), 'Building · 12 min');
});

test('no build runs', () => {
    assert.equal(text(status(false, free)), 'Free');
    assert.equal(text(status(true, free)), 'Idle, builds may start');
});

test('anything unclear is unknown, never free', () => {
    const old = JSON.stringify({time: now - 16, accepting: false, slots: [free]});
    const future = JSON.stringify({time: now + 16, accepting: false, slots: [free]});
    const cases = [null, '', '{', 'null', '[]', '{}', old, future, status(false), status(undefined, free),
        status('false', free), status(false, free, {name: 'c', state: 'unknown'}), status(false, null),
        JSON.stringify({accepting: false, slots: [free]})];
    for (const content of cases)
        assert.equal(text(content), 'Builds: unknown', String(content));
});

test('every state has its own icon', () => {
    const icons = [status(true, busy), status(false, busy), status(false, free), status(true, free), null]
        .map(content => describe(content, now).icon);
    assert.equal(new Set(icons).size, icons.length);
});
