import tsParser from "@typescript-eslint/parser";

function banPropertyEverywhere(prop, message) {
  return [
    {
      selector: `MemberExpression[property.name='${prop}']`,
      message,
    },
    {
      selector: `MemberExpression[computed=true][property.value='${prop}']`,
      message,
    },
    {
      selector: `Property[key.name='${prop}']`,
      message,
    },
    {
      selector: `Property[key.value='${prop}']`,
      message,
    },
  ];
}

const rawHtmlSinkSelectors = [
  {
    selector: "JSXAttribute[name.name='dangerouslySetInnerHTML']",
    message: "dangerouslySetInnerHTML is banned (DA-04).",
  },
  ...banPropertyEverywhere(
    "dangerouslySetInnerHTML",
    "dangerouslySetInnerHTML is banned (DA-04)."
  ),
  ...banPropertyEverywhere("innerHTML", "innerHTML is banned (DA-04)."),
  ...banPropertyEverywhere("outerHTML", "outerHTML is banned (DA-04)."),
  ...banPropertyEverywhere(
    "insertAdjacentHTML",
    "insertAdjacentHTML is banned (DA-04)."
  ),
  ...banPropertyEverywhere("srcdoc", "iframe srcdoc is banned (DA-04)."),
  ...banPropertyEverywhere("srcDoc", "iframe srcDoc is banned (DA-04)."),
  ...banPropertyEverywhere(
    "createContextualFragment",
    "createContextualFragment is banned (DA-04)."
  ),
  ...banPropertyEverywhere(
    "setHTMLUnsafe",
    "setHTMLUnsafe is banned (DA-04)."
  ),
  ...banPropertyEverywhere(
    "parseHTMLUnsafe",
    "parseHTMLUnsafe is banned (DA-04)."
  ),
  {
    selector: "JSXAttribute[name.name='srcDoc']",
    message: "iframe srcDoc is banned (DA-04).",
  },
  {
    selector: "JSXAttribute[name.name='srcdoc']",
    message: "iframe srcdoc is banned (DA-04).",
  },
  {
    selector: "NewExpression[callee.name='DOMParser']",
    message: "DOMParser is banned (DA-04).",
  },
  {
    selector:
      "CallExpression[callee.property.name='write'][callee.object.name='document']",
    message: "document.write is banned (DA-04).",
  },
  {
    selector:
      "CallExpression[callee.property.name='write'][callee.object.property.name='document']",
    message: "document.write is banned (DA-04).",
  },
  {
    selector:
      "CallExpression[callee.property.name='writeln'][callee.object.name='document']",
    message: "document.writeln is banned (DA-04).",
  },
  {
    selector:
      "CallExpression[callee.property.name='writeln'][callee.object.property.name='document']",
    message: "document.writeln is banned (DA-04).",
  },
  {
    selector: "NewExpression[callee.name='Function']",
    message: "new Function is banned (DA-04).",
  },
  {
    selector: "NewExpression[callee.property.name='Function']",
    message: "new Function is banned (DA-04).",
  },
  {
    selector: "CallExpression[callee.name='Function']",
    message: "Function() is banned (DA-04).",
  },
  {
    selector: "CallExpression[callee.property.name='Function']",
    message: "Function() is banned (DA-04).",
  },
  {
    selector: "ImportExpression[source.value=/^preact\\/compat(\\/|$)/]",
    message: "preact/compat is disallowed (DA-05).",
  },
  {
    selector: "ExportAllDeclaration[source.value=/^preact\\/compat(\\/|$)/]",
    message: "preact/compat is disallowed (DA-05).",
  },
  {
    selector: "ExportNamedDeclaration[source.value=/^preact\\/compat(\\/|$)/]",
    message: "preact/compat is disallowed (DA-05).",
  },
];

const bridgeConfinementSelectors = [
  ...banPropertyEverywhere(
    "webkit",
    "Direct WebKit bridge access is confined to src/bridge/api.ts (DA-05)."
  ),
  ...banPropertyEverywhere(
    "__alReceiveNotice",
    "Notice subscription is confined to src/bridge/api.ts (DA-05)."
  ),
  ...banPropertyEverywhere(
    "__alPendingNotices",
    "Notice buffering is confined to src/bridge/api.ts (DA-05)."
  ),
];

export default [
  {
    files: ["src/**/*.{ts,tsx,js,jsx,mjs,cjs}"],
    languageOptions: {
      parser: tsParser,
      parserOptions: {
        ecmaVersion: 2022,
        sourceType: "module",
        ecmaFeatures: { jsx: true },
      },
    },
    rules: {
      "no-eval": "error",
      "no-implied-eval": "error",
      "no-new-func": "error",
      "no-script-url": "error",
      "no-restricted-imports": [
        "error",
        {
          patterns: [
            {
              group: ["preact/compat", "preact/compat/*"],
              message: "preact/compat is disallowed (DA-05).",
            },
          ],
        },
      ],
      "no-restricted-syntax": ["error", ...rawHtmlSinkSelectors],
    },
  },
  {
    files: ["src/**/*.{ts,tsx,js,jsx,mjs,cjs}"],
    ignores: ["src/bridge/api.ts"],
    rules: {
      "no-restricted-syntax": [
        "error",
        ...rawHtmlSinkSelectors,
        ...bridgeConfinementSelectors,
      ],
    },
  },
];
