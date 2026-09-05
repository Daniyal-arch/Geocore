/// <reference types="vite/client" />

// Vite inlines these at build time; without the declaration TypeScript rejects
// the import even though the bundler handles it fine.
declare module "*.svg?raw" {
  const content: string;
  export default content;
}
