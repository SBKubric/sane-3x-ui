import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';

const read = (file) => JSON.parse(readFileSync(new URL(`../v1/${file}`, import.meta.url), 'utf8'));
const { cases } = read('fixtures/wire.json');
const { $defs } = read('common.schema.json');

for (const fixture of cases.filter((entry) => !entry.reject)) {
  test(`JS golden: ${fixture.name}`, () => {
    assert.equal(JSON.stringify(JSON.parse(fixture.wire)), fixture.wire);
  });
}

for (const fixture of cases.filter((entry) => entry.reject === 'pattern' && !entry.path.length)) {
  test(`ECMAScript schema pattern: ${fixture.name}`, () => {
    let schema = $defs[fixture.schema];
    while (schema.$ref) schema = $defs[schema.$ref.split('/').at(-1)];
    assert.equal(new RegExp(schema.pattern, 'u').test(JSON.parse(fixture.wire)), false);
  });
}

test('changing a large revision from string to JSON number loses precision', () => {
  const valid = cases.find(({ name }) => name === 'large-revision');
  const invalid = cases.find(({ name }) => name === 'numeric-revision');
  assert.equal(JSON.parse(valid.wire), invalid.wire);
  assert.notEqual(String(JSON.parse(invalid.wire)), invalid.wire);
});
