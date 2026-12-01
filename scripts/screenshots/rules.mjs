// The two built-in rules of assertSynthetic. They are in their own file so
// rules.test.mjs can pin their behaviour (`npm test`).

export const FIXED_RULES = [
  // A drive path with either slash (`C:\Users`, `C:/Users`).
  { name: 'a Windows path', re: /\b[A-Za-z]:[\\/]/ },
  // Any address outside example.com/.net/.org and sitebin.io. An @ right after
  // whitespace or "=" is not an address (the start page's hint writes
  // `files=@index.html`). A domain must END at the allowed name: neither
  // example.com.attacker.io nor example.com.au passes.
  {
    name: 'an address outside the example domains',
    re: /(?<=[^\s=])@(?!(?:example\.(?:com|net|org)|sitebin\.io)(?![\w-]|\.\w))[\w.-]+\.[a-z]{2,}/i,
  },
];

// firstRule returns the first built-in rule the text breaks, or null.
export function firstRule(text) {
  for (const r of FIXED_RULES) if (r.re.test(text)) return r;
  return null;
}
