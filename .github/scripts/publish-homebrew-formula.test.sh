#!/usr/bin/env bash
# Security tests for the Homebrew formula publish workflow.
# They fail while a plugins/agento11y tag can put Ruby into the formula that
# runs when the formula file is loaded. Exits non-zero on any failure.
#
# Run: ./.github/scripts/publish-homebrew-formula.test.sh

set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$ROOT"

exec ruby - "$ROOT" <<'RUBY'
# frozen_string_literal: true

require "digest"
require "fileutils"
require "open3"
require "tmpdir"
require "yaml"

root = ARGV.fetch(0)
workflow_path = File.join(root, ".github/workflows/publish-homebrew-formula.yml")
template_dir = File.join(root, ".github/homebrew")
workflow = YAML.load_file(workflow_path)
steps = workflow.dig("jobs", "publish", "steps")
raise "publish job steps missing" unless steps.is_a?(Array)

# Formula class-body evaluation, same operation as
# Formulary.load_formula's module_eval (Homebrew 7.0.25,
# Library/Homebrew/formulary/load.rb). DSL calls return without raising, which
# is what Formula#desc, Homepage::DSL#homepage, SoftwareSpec#url, Resource#url,
# DownloadStrategyDetector.detect, and DependencyCollector#add do for the
# ordinary strings in this template. Injected statements are separate Ruby
# statements and are not dispatched through method_missing.
module FormulaLoad
  class Formula
    # Kernel#test would otherwise run for the formula's `test do` block.
    def self.test(*)
      nil
    end

    def self.method_missing(*, **, &)
      nil
    end

    def self.respond_to_missing?(*)
      true
    end
  end

  def self.creates_files?(source)
    Dir.mktmpdir do |dir|
      error = nil
      Dir.chdir(dir) do
        mod = Module.new
        mod.module_eval(source, "agento11y.rb")
      rescue SystemExit, StandardError, ScriptError => e
        error = e
      end
      created = Dir.children(dir)
      [!created.empty?, created, error]
    end
  end
end

def parse_outputs(text)
  outputs = {}
  index = 0
  while index < text.length
    newline = text.index("\n", index)
    if newline.nil?
      line = text[index..]
      index = text.length
    else
      line = text[index...newline]
      index = newline + 1
    end
    next if line.empty?

    equals = line.index("=")
    heredoc = line.index("<<")
    if equals && (heredoc.nil? || equals < heredoc)
      key, value = line.split("=", 2)
      outputs[key] = value
    elsif heredoc && (equals.nil? || heredoc < equals)
      key, delimiter = line.split("<<", 2)
      start = index
      finish = index
      loop do
        break if index >= text.length

        newline = text.index("\n", index)
        if newline.nil?
          current = text[index..]
          index = text.length
          nl = nil
        else
          current = text[index...newline]
          nl = "\n"
          index = newline + 1
        end
        break if current == delimiter

        raise "unterminated output #{key}" if nl.nil?

        finish = index - nl.length
      end
      outputs[key] = finish > start ? text[start...finish] : ""
    else
      raise "unreadable output line #{line.inspect}"
    end
  end
  outputs
end

def resolve_expr(value, step_outputs, inputs)
  return value unless value.is_a?(String)

  value.gsub(/\$\{\{\s*([^}]+?)\s*\}\}/) do
    expr = Regexp.last_match(1).strip
    case expr
    when "inputs.tag"
      inputs["tag"].to_s
    when "github.repository"
      "grafana/agento11y"
    when /\Asteps\.([A-Za-z0-9_-]+)\.outputs\.([A-Za-z0-9_-]+)\z/
      step_outputs.fetch(Regexp.last_match(1)).fetch(Regexp.last_match(2))
    else
      raise "unhandled expression #{expr}"
    end
  end
end

def step_runs?(condition, step_outputs)
  return true if condition.nil? || condition == ""

  unless condition =~ /\Asteps\.([A-Za-z0-9_-]+)\.outputs\.([A-Za-z0-9_-]+) != 'true'\z/
    raise "unhandled step condition #{condition.inspect}"
  end

  step_outputs.fetch(Regexp.last_match(1)).fetch(Regexp.last_match(2)) != "true"
end

def snapshot(work, quar)
  Dir.glob(File.join(work, "**", "*.rb"), File::FNM_DOTMATCH).each do |path|
    next unless File.file?(path)
    rel = path.delete_prefix("#{work}/")
    next if rel.start_with?(".github/homebrew/")

    data = File.binread(path)
    dest = File.join(quar, "#{Digest::SHA256.hexdigest(data)}.rb")
    File.binwrite(dest, data) unless File.exist?(dest)
  end
end

def valid_git_tag?(tag)
  system("git", "check-ref-format", "--allow-onelevel", "refs/tags/#{tag}", out: File::NULL, err: File::NULL)
end

# GitHub Actions tag filter: '*' matches within one path segment.
# .github/workflows/publish-homebrew-formula.yml triggers on plugins/agento11y/v*
def trigger_selects?(tag)
  prefix = "plugins/agento11y/v"
  return false unless tag.start_with?(prefix)

  !tag.delete_prefix(prefix).include?("/")
end

def run_publish(inputs:, github_ref:, steps:, template_dir:)
  Dir.mktmpdir do |work|
    FileUtils.mkdir_p(File.join(work, ".github/homebrew"))
    FileUtils.cp_r(Dir.glob(File.join(template_dir, "*")), File.join(work, ".github/homebrew"))
    # The checkout step creates this directory before the formula is staged.
    FileUtils.mkdir_p(File.join(work, "tap"))
    bindir = File.join(work, "bin")
    FileUtils.mkdir_p(bindir)
    # The sha step only forwards a 64-hex digest. The archive host is not
    # contacted; the wrapper stands in for curl so the step's own URL assembly
    # and digest check still run.
    File.write(File.join(bindir, "curl"), <<~'SH')
      #!/bin/sh
      out=""
      prev=""
      for arg in "$@"; do
        if [ "$prev" = "-o" ]; then
          out=$arg
        fi
        prev=$arg
      done
      if [ -n "$out" ]; then
        printf 'source-tarball' > "$out"
      fi
      exit 0
    SH
    FileUtils.chmod(0o755, File.join(bindir, "curl"))

    quar = File.join(work, ".snapshots")
    FileUtils.mkdir_p(quar)
    step_outputs = {}
    failed = nil
    ran = []

    steps.each do |step|
      name = step["name"]
      if failed
        ran << [name, "skipped-after-failure"]
        next
      end
      unless step_runs?(step["if"], step_outputs)
        ran << [name, "condition-skipped"]
        next
      end
      unless step["run"]
        ran << [name, "action-not-invoked"]
        next
      end

      output_file = File.join(work, "step-output-#{ran.length}")
      File.write(output_file, "")
      env = {
        "PATH" => "#{bindir}:#{ENV.fetch("PATH")}",
        "HOME" => work,
        "TMPDIR" => work,
        "GITHUB_OUTPUT" => output_file,
        "GITHUB_WORKSPACE" => work,
        "GITHUB_REF" => github_ref.to_s,
        "INPUT_TAG" => inputs["tag"].to_s
      }
      (step["env"] || {}).each do |key, value|
        env[key] = resolve_expr(value, step_outputs, inputs)
      end
      script = File.join(work, "step-#{ran.length}.sh")
      File.write(script, step["run"])

      stop = false
      watcher = Thread.new do
        until stop
          snapshot(work, quar)
          sleep 0.005
        end
      end
      _stdout, stderr, status = Open3.capture3(env, "bash", "--noprofile", "--norc", script, chdir: work)
      stop = true
      watcher.join
      snapshot(work, quar)
      produced = parse_outputs(File.read(output_file))
      step_outputs[step["id"]] = produced if step["id"]
      ran << [name, status.exitstatus, stderr]
      failed = name if status.exitstatus != 0
    end

    sources = Dir.children(quar).sort.map { |name| File.binread(File.join(quar, name)) }
    loads = sources.map { |source| FormulaLoad.creates_files?(source) }
    {
      ran: ran,
      failed: failed,
      sources: sources,
      executed: loads.any? { |created, _files, _error| created },
      load_errors: loads.filter_map { |_created, _files, error| error }
    }
  end
end

def check(label)
  yield
  puts "PASS #{label}"
rescue StandardError => e
  puts "FAIL #{label}"
  puts "  #{e.message}"
  $failures += 1
end

$failures = 0

# Tag text with no hyphen. The characters are legal in a git tag and in the
# workflow's plugins/agento11y/v* filter, and they close the formula's double
# quoted strings.
tag_push = 'plugins/agento11y/v9.9.9";Kernel.system("touch","pwned");"'
dispatch = 'plugins/agento11y/v9.9.8";File.write("owned","1");"'
hyphenated = 'plugins/agento11y/v9.9.7-rc.1";Kernel.system("touch","pwned");"'
stable = "plugins/agento11y/v1.2.3"

[tag_push, dispatch, hyphenated].each do |tag|
  version = tag.delete_prefix("plugins/agento11y/v")
  raise "harness tag is not a publishable ref: #{tag}" unless valid_git_tag?(tag) && trigger_selects?(tag)
  raise "harness tag contains a hyphen and would miss the injection case: #{tag}" if tag != hyphenated && version.include?("-")
end

check("stable tag still publishes a formula that does not run code when loaded") do
  result = run_publish(
    inputs: { "tag" => "" },
    github_ref: "refs/tags/#{stable}",
    steps: steps,
    template_dir: template_dir
  )
  names = result[:ran].map(&:first)
  unless names.include?("Resolve tag and version") &&
         names.include?("Render formula from template") &&
         names.include?("Stage formula in tap") &&
         names.include?("Open tap pull request")
    raise "publish steps were not exercised: #{result[:ran].inspect}"
  end
  raise "stable publish failed at #{result[:failed]}: #{result[:ran].inspect}" if result[:failed]
  raise "stable publish did not stage a formula" if result[:sources].empty?
  raise "stable formula ran code or failed to load: #{result[:executed]} #{result[:load_errors].map(&:class)}" if result[:executed] || !result[:load_errors].empty?
end

check("tag push cannot make the published formula run the tag text on load") do
  result = run_publish(
    inputs: { "tag" => "" },
    github_ref: "refs/tags/#{tag_push}",
    steps: steps,
    template_dir: template_dir
  )
  raise "formula staged by the publish path executed tag text when loaded" if result[:executed]
end

check("workflow_dispatch tag cannot make the published formula run the tag text on load") do
  result = run_publish(
    inputs: { "tag" => dispatch },
    github_ref: "refs/heads/main",
    steps: steps,
    template_dir: template_dir
  )
  raise "formula staged by the publish path executed tag text when loaded" if result[:executed]
end

check("pre-release tag text cannot make the published formula run code when loaded") do
  result = run_publish(
    inputs: { "tag" => "" },
    github_ref: "refs/tags/#{hyphenated}",
    steps: steps,
    template_dir: template_dir
  )
  raise "formula staged by the publish path executed tag text when loaded" if result[:executed]
end

puts "failed: #{$failures}"
exit($failures.zero? ? 0 : 1)
RUBY
