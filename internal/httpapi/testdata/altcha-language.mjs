// Runs the script the server sends as /_sitebin/altcha.js on stand-ins for a
// page, and says which strings the widget takes on it. Started by
// TestCaptchaSpeaksThePagesLanguage with the script's path.
import { pathToFileURL } from "node:url";

const script = pathToFileURL(process.argv[2]).href;
const later = () => new Promise((done) => setTimeout(done));

// The little of a browser the script touches while it loads.
globalThis.HTMLElement = class {};
globalThis.customElements = { define() {}, get() {} };
let observers = [];
globalThis.MutationObserver = class {
  constructor(callback) { this.callback = callback; }
  observe(node, options) { if (options.attributeFilter?.includes("lang")) observers.push(this.callback); }
};
const node = () => ({ append() {}, appendChild() {}, setAttribute() {}, style: {} });

let loads = 0;
async function page({ lang = "", browser = ["en-US"], before, after, attribute = "" }) {
  observers = [];
  globalThis.document = {
    documentElement: { lang }, head: node(), body: node(),
    createElement: node, createTextNode: node, getElementById: () => null, querySelector: () => null, querySelectorAll: () => [], addEventListener() {},
  };
  Object.defineProperty(globalThis, "navigator", { value: { languages: browser }, configurable: true });
  globalThis.$altcha = undefined;
  if (before) before();
  await import(`${script}?${++loads}`);
  if (after) after(globalThis.$altcha);
  await later();
  return () => shown(attribute);
}

// The strings the widget takes: its own lookup (altcha 3.2.3, getI18nStrings),
// with the language its settings or its attribute name in front.
function shown(attribute) {
  const all = read(globalThis.$altcha.i18n);
  const asked = [attribute || globalThis.$altcha.defaults.get("language") || "", document.documentElement.lang, ...navigator.languages];
  const codes = Object.keys(all).map((code) => code.toLowerCase());
  const primary = (code) => code.split("-")[0];
  let found = null;
  for (const tag of asked.map((t) => t.toLowerCase())) {
    found ||= (all[tag] ? tag : null) || codes.find((code) => primary(code) === primary(tag)) || null;
  }
  return all[found] || all.en;
}

function read(scope) {
  let value;
  scope.store.subscribe((v) => { value = v; })();
  return value;
}

let failed = 0;
function expect(name, got, want) {
  if (got === want) return;
  failed++;
  console.log(`${name}: ${JSON.stringify(got)}, want ${JSON.stringify(want)}`);
}

const german = "Ich bin kein Roboter", english = "I'm not a robot", french = "Je ne suis pas un robot";

// The page's language, whatever the visitor's browser speaks.
for (const [lang, want] of Object.entries({
  de: german, "de-AT": german, "de-CH": german, de_DE: german, DE: german,
  en: english, "en-GB": english,
  "": english, xx: english, "not a language": english,
  fr: french, "fr-BE": french, "it-CH": "Non sono un robot", no: "Jeg er ikke en robot", nn: "Jeg er ikke en robot",
  pt: "Eu não sou um robô", "pt-PT": "Não sou um robô", zh: "我不是机器人", "zh-Hant": "我不是機器人", "zh-HK": "我唔係機械人",
})) {
  expect(`<html lang="${lang}">`, (await page({ lang, browser: ["it-IT", "it"] }))().label, want);
}
expect("es is Spain's Spanish", (await page({ lang: "es" }))().waitAlert, "Verificando... por favor espere.");
expect("es-MX is Latin America's", (await page({ lang: "es-MX" }))().waitAlert, "Verificando... por favor espera.");
expect("fr is France's French", (await page({ lang: "fr" }))().expired, "La vérification a expiré. Essayez à nouveau.");

// Right to left is the widget's own rule, by the code it found.
await page({ lang: "ar-EG" });
expect("ar-EG", globalThis.$altcha.defaults.get("language"), "ar");

// The widget's own attribute names another language.
expect("language=\"fr\" on a German page", (await page({ lang: "de", attribute: "fr" }))().label, french);

// Every language says everything English says.
await page({});
const all = read(globalThis.$altcha.i18n);
expect("languages", Object.keys(all).length, 62);
for (const [code, strings] of Object.entries(all)) {
  expect(`${code} is complete`, Object.keys(all.en).filter((key) => !strings[key]).join(), "");
}
expect("the German audio line", all.de.enterCodeAria.includes("die Audio"), false);

// A page that changes its language after the script ran.
const switched = await page({ lang: "en" });
document.documentElement.lang = "de";
observers.forEach((changed) => changed());
expect("a page that became German", switched().label, german);

// A site's own strings, set after the script as its docs show.
const own = { ...all.en, label: "own" };
const set = (code) => (altcha) => altcha.i18n.set(code, own);
for (const [name, options] of Object.entries({
  "its own German": { lang: "de", after: set("de") },
  "its own German, de-AT": { lang: "de-AT", after: set("de") },
  "its own de-at on a German page": { lang: "de", after: set("de-at") },
  "its own text in the place of English": { lang: "de", after: set("en") },
  "its own German, page without a language, German browser": { browser: ["de-DE", "de"], after: set("de") },
  "its own German before the page became German": { lang: "de", after: (altcha) => {
    document.documentElement.lang = "en"; set("de")(altcha); document.documentElement.lang = "de"; observers.forEach((changed) => changed());
  } },
})) {
  expect(name, (await page(options))().label, "own");
}
expect("its own German, page without a language, English browser", (await page({ after: set("de") }))().label, english);
// The page's language goes before the visitor's: own strings for one language
// stay off the pages in another, whatever the browser lists.
for (const [lang, code, browser, want] of [
  ["fr", "de", ["fr-CH", "fr", "de-CH", "de", "en"], french],
  ["it-CH", "de", ["de-AT", "de", "en"], "Non sono un robot"],
  ["de-AT", "fr", ["fr-FR", "fr", "de"], german],
  ["de", "fr", ["en-US"], german],
  ["en", "de", ["de-DE", "de", "en"], english],
  ["de", "de", ["fr-CH", "fr", "de"], "own"],
  ["no", "nb", ["en-US", "de"], "own"],
  // No translation for the page's language: its own strings, else the browser's pick.
  ["gsw", "gsw", ["de-CH", "de"], "own"],
  ["xx", "de", ["fr", "de", "en"], "own"],
  ["", "de", ["fr", "de", "en"], "own"],
  // Strings in the place of English stand on every page without own ones.
  ["de", "en", ["fr", "de"], "own"],
]) {
  expect(`own ${code} on <html lang="${lang}">, browser ${browser}`, (await page({ lang, browser, after: set(code) }))().label, want);
}
expect("own English and German on a German page", (await page({ lang: "de", browser: ["en-US", "en"], after: (altcha) => {
  altcha.i18n.set("en", { ...own, label: "own English" }); set("de")(altcha); } }))().label, "own");
expect("its own German built on ours", (await page({ lang: "de", after: (altcha) =>
  altcha.i18n.set("de", { ...altcha.i18n.get("de"), verified: "own" }) }))().verified, "own");

// Set before the script: ALTCHA's registry, made by one of its own language files.
const store = (value = {}) => {
  let listeners = [];
  const scope = { store: {
    subscribe(listener) { listeners.push(listener); listener(value); return () => { listeners = listeners.filter((l) => l !== listener); }; },
    set(next) { value = next; listeners.forEach((l) => l(value)); },
  } };
  scope.get = (name) => value[name];
  scope.set = (name, entry) => scope.store.set(typeof name === "string" ? { ...value, [name]: entry } : { ...value, ...name });
  return scope;
};
const registry = (strings, defaults) => () => {
  globalThis.$altcha = { algorithms: new Map(), defaults: store(defaults), i18n: store(strings), instances: new Set(), plugins: new Set() };
};
expect("its own German, set before the script", (await page({ lang: "de", before: registry({ de: own }) }))().label, "own");

// A site that chose the widget's language itself keeps its choice.
expect("the site's default language, set before", (await page({ lang: "de", before: registry({}, { language: "fr" }) }))().label, french);
expect("the site's default language, set after", (await page({ lang: "de", after: (altcha) => {
  altcha.defaults.set("language", "fr"); altcha.i18n.set("it", { ...own }); } }))().label, french);

console.log(failed ? `${failed} failed` : "ok");
process.exit(failed ? 1 : 0);
