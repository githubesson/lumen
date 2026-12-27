const createPodfileWorkaround = require("./createPodfileWorkaround");

const WORKAROUND_COMMENT =
  "# Work around MMKVCore failing to see memset_s() (C11 Annex K)";

// MMKV 2.4.1 added a secure_wipe() helper that calls memset_s() on Apple
// platforms. Apple only declares memset_s() when __STDC_WANT_LIB_EXT1__ is set
// before <string.h> is first read, and MMKVCore's own #define lands too late:
// CocoaPods force-includes a prefix header that imports UIKit — and therefore
// <string.h> — ahead of every source file in the pod. Defining it as a build
// setting puts it on the compiler command line, which is processed before any
// header. MMKV is pulled in unpinned by react-native-background-downloader
// ("MMKV >= 1.2.0"), so this cannot be dodged by staying on 2.4.0.
const WORKAROUND_SNIPPET = `    ${WORKAROUND_COMMENT}
    installer.pods_project.targets.each do |target|
      next unless target.name == 'MMKVCore'

      target.build_configurations.each do |build_config|
        defines = build_config.build_settings['GCC_PREPROCESSOR_DEFINITIONS'] || '$(inherited)'
        defines = defines.join(' ') if defines.is_a?(Array)
        next if defines.include?('__STDC_WANT_LIB_EXT1__')

        build_config.build_settings['GCC_PREPROCESSOR_DEFINITIONS'] = "#{defines} __STDC_WANT_LIB_EXT1__=1"
      end
    end`;

module.exports = createPodfileWorkaround({
  name: "withMMKVCoreAnnexKWorkaround",
  version: "1.0.0",
  label: "MMKVCore Annex K",
  marker: WORKAROUND_COMMENT,
  snippet: WORKAROUND_SNIPPET,
});
