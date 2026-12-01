import test from 'node:test';
import assert from 'node:assert/strict';
import { firstRule } from './rules.mjs';

const refused = ['a@b.co', 'first.last@sub.domain.test', 'rené@firma.test', 'josé@x.com', '"john doe"@x.com', "abc'@x.com",
  'a@example.com.attacker.io', 'a@example.com.au', String.raw`C:\Users\someone`,'C:/Users/someone'];
const allowed = ['team@example.com', 'x@example.org.', 'files=@index.html', 'write to demo@example.net, please', 'a@sitebin.io',
  'see http://host.example/path', 'at 10:00'];

for (const s of refused) test(`refuses ${s}`, () => assert.ok(firstRule(s), s));
for (const s of allowed) test(`allows ${s}`, () => assert.equal(firstRule(s), null, s));
