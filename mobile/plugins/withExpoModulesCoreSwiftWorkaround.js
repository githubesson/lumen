const createPodfileWorkaround = require("./createPodfileWorkaround");

const WORKAROUND_COMMENT =
  "# Work around Xcode 26 Swift compiler crash in ExpoModulesCore";

const WORKAROUND_SNIPPET = `    ${WORKAROUND_COMMENT}
    installer.pods_project.targets.each do |target|
      next unless target.name == 'ExpoModulesCore'

      target.build_configurations.each do |build_config|
        build_config.build_settings['SWIFT_VERSION'] = '5.10'
        build_config.build_settings['SWIFT_STRICT_CONCURRENCY'] = 'minimal'
        build_config.build_settings['SWIFT_COMPILATION_MODE'] = 'singlefile'
      end
    end`;

module.exports = createPodfileWorkaround({
  name: "withExpoModulesCoreSwiftWorkaround",
  version: "1.0.0",
  label: "ExpoModulesCore Swift",
  marker: WORKAROUND_COMMENT,
  snippet: WORKAROUND_SNIPPET,
});
