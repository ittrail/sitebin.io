// Sitebin serves this file as /_sitebin/altcha.js, with the ALTCHA widget and
// its official translations in the place of the marker below. It lets the
// widget speak the page's language: <html lang="de"> is German, a language
// without a translation is English. The widget alone would ask the visitor's
// browser next, and a page would show a captcha in another language than its own.

// Strings a site set before this script: the translations must not replace them.
const siteStrings = {};
globalThis.$altcha?.i18n.store.subscribe((all) => Object.assign(siteStrings, all))();

/* altcha.i18n.min.js */

{
  const { defaults, i18n } = globalThis.$altcha;
  const primary = (code) => code.toLowerCase().split("-")[0];

  let shipped;
  i18n.store.subscribe((all) => { shipped = { ...all }; })();
  // The official German of these three is wrong or stilted.
  i18n.set("de", shipped.de = {
    ...shipped.de,
    enterCodeAria: "Geben Sie den Code ein, den Sie hören. Drücken Sie die Leertaste, um das Audio abzuspielen.",
    getAudioChallenge: "Code als Audio abspielen",
    loading: "Wird geladen...",
  });
  i18n.set(siteStrings);

  // Which translation to take when there is none for the region.
  const usual = { es: "es-419", fr: "fr-fr", nn: "nb", no: "nb", pt: "pt-pt" };

  function translation(tag) {
    let locale;
    try {
      // maximize() adds the usual region: fr is fr-FR, zh-Hant is zh-TW.
      locale = new Intl.Locale(tag.replaceAll("_", "-")).maximize();
    } catch {
      return undefined; // no language, or none that exists
    }
    const { language, region = "" } = locale;
    const exact = `${language}-${region.toLowerCase()}`;
    return shipped[exact] ? exact : usual[language] ?? Object.keys(shipped).find((code) => primary(code) === language);
  }

  // The site's own strings, if they are for the page's language. Only where that
  // has no translation may the visitor's browser pick among them, as it always
  // did. Strings in the place of English stand on every page without own ones:
  // that is how sites translated the widget when it had English only.
  function siteOwn(all) {
    const own = Object.keys(all).filter((code) => all[code] !== shipped[code]);
    const codes = ["en", ...own];
    const { lang } = document.documentElement;
    for (const tag of translation(lang) ? [lang] : [lang, ...navigator.languages]) {
      const code = codes.find((c) => c === tag.toLowerCase()) ?? codes.find((c) => primary(c) === primary(tag));
      if (code) return own.includes(code) ? code : undefined;
    }
    return own.includes("en") ? "en" : undefined;
  }

  // The answer is the widget's default language, so a language attribute on
  // the widget still goes first, and a default the site sets is left alone.
  let strings;
  let chosen;
  function choose() {
    if (defaults.get("language") !== chosen) return;
    chosen = siteOwn(strings) ?? translation(document.documentElement.lang) ?? "en";
    defaults.set("language", chosen);
  }
  i18n.store.subscribe((all) => { strings = all; choose(); });
  new MutationObserver(choose).observe(document.documentElement, { attributeFilter: ["lang"] });
}
