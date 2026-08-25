// @ts-check
import eslint from '@eslint/js';
import tseslint from 'typescript-eslint';

export default tseslint.config(
  {
    ignores: ['dist/**', 'node_modules/**', 'coverage/**', 'src/gen/**'],
  },

  eslint.configs.recommended,
  // Type-aware linting. The rules that actually catch bugs — unawaited
  // promises, unsafe `any` propagation — need type information, which the
  // syntax-only preset does not have.
  ...tseslint.configs.recommendedTypeChecked,

  {
    languageOptions: {
      parserOptions: {
        projectService: true,
        tsconfigRootDir: import.meta.dirname,
      },
    },

    rules: {
      // A floating promise in a request handler is a request that silently
      // does nothing. This is the single highest-value rule in the set.
      '@typescript-eslint/no-floating-promises': 'error',
      '@typescript-eslint/no-misused-promises': 'error',

      // Nest's DI relies on decorator metadata and parameter properties, so
      // some interface-shaped classes are legitimately empty.
      '@typescript-eslint/no-extraneous-class': 'off',

      // An unused argument is often a deliberate signature match (Express
      // error middleware needs four parameters); an underscore says so.
      '@typescript-eslint/no-unused-vars': [
        'error',
        { argsIgnorePattern: '^_', varsIgnorePattern: '^_' },
      ],

      'no-console': ['error', { allow: ['warn', 'error'] }],
      eqeqeq: ['error', 'always', { null: 'ignore' }],
    },
  },

  {
    files: ['**/*.spec.ts'],
    rules: {
      // Test doubles are deliberately loosely typed; enforcing full safety on
      // a mock produces casts that hide nothing and help nobody.
      '@typescript-eslint/no-unsafe-assignment': 'off',
      '@typescript-eslint/no-unsafe-member-access': 'off',
      '@typescript-eslint/no-unsafe-argument': 'off',
      '@typescript-eslint/unbound-method': 'off',
    },
  },
);
