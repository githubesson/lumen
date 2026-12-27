const { createRunOncePlugin, withPodfile } = require("expo/config-plugins");

const postInstall = /(react_native_post_install\([\s\S]*?\n\s*\))/m;

module.exports = function createPodfileWorkaround({ name, version, label, marker, snippet }) {
  const withWorkaround = (config) => withPodfile(config, (config) => {
    const { contents } = config.modResults;
    if (contents.includes(marker)) return config;
    if (!postInstall.test(contents)) {
      throw new Error(
        `Cannot add ${label} workaround because ios/Podfile format was not recognized.`,
      );
    }
    config.modResults.contents = contents.replace(postInstall, `$1\n\n${snippet}`);
    return config;
  });

  return createRunOncePlugin(withWorkaround, name, version);
};
