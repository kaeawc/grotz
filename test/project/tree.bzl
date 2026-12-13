"""A rule whose output is a directory, which a genrule can't declare."""

def _tree_impl(ctx):
    out = ctx.actions.declare_directory(ctx.label.name)
    ctx.actions.run_shell(
        outputs = [out],
        command = "cd %s && %s" % (out.path, ctx.attr.cmd),
        env = ctx.attr.env,
    )
    return DefaultInfo(files = depset([out]))

tree = rule(_tree_impl, attrs = {"cmd": attr.string(), "env": attr.string_dict()})
