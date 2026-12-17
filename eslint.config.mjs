import js from "@eslint/js";

export default [
  js.configs.recommended,
  {
    files: ["internal/**/*.js"],
    languageOptions: { globals: { Bun: "readonly", process: "readonly" } },
  },
];
