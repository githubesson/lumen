// Metro resolves imported image assets to React Native resource IDs.
declare module "*.webp" {
  const resource: number;
  export default resource;
}
